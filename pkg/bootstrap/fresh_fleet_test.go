// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"helm.sh/helm/v3/pkg/release"

	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

func fleetKernelConfig(t *testing.T, values map[string]any) *protoKernel.Config {
	t.Helper()
	k, err := protoKernel.ConfigFromBytes([]byte(values["kernel0"].(map[string]any)["config"].(string)))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestFreshFleetHandoff(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	cfg := personalFixtureConfig()
	cfg.Topology.KernelNodes = 1
	dir := writeDeploymentFixture(t, cfg)
	images := "image_digests:\n"
	for _, project := range pinnedProjects {
		images += "  " + project + ": sha256:" + strings.Repeat("ab", 32) + "\n"
	}
	writeTestFile(t, filepath.Join(dir, "images.yaml"), images)
	want := fixtureReceipt()
	want.namespace = "tac-prod"
	writeTestFile(t, filepath.Join(dir, "services", "kernel.yaml"), "cluster_id: "+want.cluster+"\ninstallation:\n  installation_id: "+want.installation+"\n  volume_id: "+want.volumeUID+"\n")
	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	original := string(dc.BootstrapYAMLs[0])
	expected := fleetKernelConfig(t, ServiceConfigValues(dc))
	if expected.GetTenantNamespaceDeployment() != "" || dc.Kernel.GetTenantNamespaceDeployment() != "" {
		t.Fatal("ordinary bootstrap enabled Kernel provisioning")
	}
	before := proto.Clone(dc.Cfg)
	kernel := proto.Clone(dc.Kernel)
	g, err := newGenerator()
	if err != nil {
		t.Fatal(err)
	}
	full, err := g.WithKernelConfig(dc.Kernel).ForFreshHandoff().Generate(dc.Cfg, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := renderPinnedChart(full, want.namespace, ServiceConfigValues(dc))
	if err != nil {
		t.Fatal(err)
	}
	ch, values, err := freshFleetRender(g, dc, want, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ch.Files["Chart.yaml"]), "tacplus.dev/ownership: fleet-v1") {
		t.Fatal("mixed ownership")
	}
	for path := range ch.Files {
		if strings.Contains(path, "stratum-") {
			t.Fatalf("tenant template %s", path)
		}
	}
	for key := range values {
		if strings.HasPrefix(key, "stratum-") {
			t.Fatalf("tenant value %s", key)
		}
	}
	if !proto.Equal(before, dc.Cfg) || !proto.Equal(kernel, dc.Kernel) || len(dc.Kernel.GetTenants()) != 3 || !declaresPersonalIdentity(dc.Cfg) {
		t.Fatal("lost bootstrap inventory")
	}
	expected.TenantNamespaceDeployment = dc.Cfg.GetDeployment()
	groups, err := tenantWorkloads(dc.Cfg, manifest)
	if err != nil {
		t.Fatal(err)
	}
	actual := fleetKernelConfig(t, values)
	if len(actual.GetTenants()) != len(expected.GetTenants()) {
		t.Fatal("wrong tenant count")
	}
	for i, tenant := range actual.GetTenants() {
		if len(tenant.GetWorkloads()) == 0 {
			t.Fatal("missing tenant workloads")
		}
		for _, doc := range tenant.GetWorkloads() {
			if !strings.Contains(doc.GetManifestYaml(), "tac-prod-"+tenant.GetTid()) {
				t.Fatal("workload missing its tenant namespace")
			}
		}
		for _, raw := range groups[expected.Tenants[i].GetTid()] {
			expected.Tenants[i].Workloads = append(expected.Tenants[i].Workloads, &protoKernel.BootstrapWorkload{ManifestYaml: raw})
		}
	}
	if !proto.Equal(actual, expected) {
		t.Fatal("unexpected changes to fleet bootstrap")
	}
	// With the same Kernel payload, splitting ownership must preserve every object.
	fullValues := ServiceConfigValues(dc)
	fullValues["kernel0"] = values["kernel0"]
	complete, err := renderPinnedChart(full, want.namespace, fullValues)
	if err != nil {
		t.Fatal(err)
	}
	projected, err := renderPinnedChart(ch, want.namespace, values)
	if err != nil {
		t.Fatal(err)
	}
	for _, tenant := range actual.GetTenants() {
		for _, workload := range tenant.GetWorkloads() {
			projected += "\n---\n" + workload.GetManifestYaml()
		}
	}
	if !maps.Equal(manifestObjects(t, &release.Release{Manifest: complete}), manifestObjects(t, &release.Release{Manifest: projected})) {
		t.Fatal("fleet and tenant handoff did not reproduce the full chart")
	}
	if string(dc.BootstrapYAMLs[0]) != original {
		t.Fatal("rewrote Kernel bootstrap")
	}
	t.Run("reject oversized aggregate before install", func(t *testing.T) {
		inflated := manifest
		for i := 0; i < 6; i++ {
			inflated += fmt.Sprintf("\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  namespace: tac-prod-%s\n  name: extra-%d\ndata:\n  payload: %s\n", actual.Tenants[0].GetTid(), i, strings.Repeat("x", 180000))
		}
		if _, _, err := freshFleetRender(g, dc, want, inflated); err == nil || !strings.Contains(err.Error(), "bootstrap exceeds") {
			t.Fatal("expected aggregate bootstrap size rejection")
		}
	})
	t.Run("deployment overrides stale bootstrap", func(t *testing.T) {
		stale := proto.Clone(expected).(*protoKernel.Config)
		stale.TenantNamespaceDeployment = "other"
		stale.Tenants[0].Workloads[0].ManifestYaml = "stale"
		data, err := protoKernel.ConfigToYAML(stale)
		if err != nil {
			t.Fatal(err)
		}
		d := *dc
		d.BootstrapYAMLs = [][]byte{data}
		_, values, err := freshFleetRender(g, &d, want, manifest)
		if err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(fleetKernelConfig(t, values), expected) {
			t.Fatal("stale bootstrap overrode the fleet deployment")
		}
	})
	if _, err := g.ForFreshFleet().Generate(dc.Cfg, 0, false); err == nil {
		t.Fatal("implicit conversion")
	}
	for _, tc := range []string{"empty-deployment", "wrong-volume", "changed-membership", "missing-tenant", "wrong-type", "missing-typing", "extra-seed", "missing-members", "missing-people-type", "missing-pod"} {
		t.Run(tc, func(t *testing.T) {
			d := *dc
			r := want
			k, err := protoKernel.ConfigFromBytes(dc.BootstrapYAMLs[0])
			if err != nil {
				t.Fatal(err)
			}
			switch tc {
			case "empty-deployment":
				d.Cfg = proto.Clone(dc.Cfg).(*protoOperator.Config)
				d.Cfg.Deployment, d.Cfg.Namespace = "", r.namespace
			case "changed-membership":
				d.Cfg = proto.Clone(dc.Cfg).(*protoOperator.Config)
				d.Cfg.Tenants[0] = "other"
			case "wrong-volume":
				r.volumeUID = r.installation
			case "missing-tenant":
				k.Tenants = k.Tenants[:2]
			case "wrong-type":
				k.Tenants[0].TenantType = "different"
			case "missing-typing":
				k.Tenants[0].TenantType = ""
			case "extra-seed":
				k.Tenants = append(k.Tenants, k.Tenants[0])
			case "missing-members":
				k.Tenants[0].StratumSeedMembers = nil
			case "missing-people-type":
				k.TenantTypes = k.TenantTypes[:2]
			case "missing-pod":
				d.PodConfigs = nil
			}
			data, err := protoKernel.ConfigToYAML(k)
			if err != nil {
				t.Fatal(err)
			}
			d.BootstrapYAMLs = [][]byte{data}
			if _, _, err := freshFleetRender(g, &d, r, manifest); err == nil {
				t.Fatal("accepted incomplete handoff")
			}
		})
	}
}
