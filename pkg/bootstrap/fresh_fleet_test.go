// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

func TestFreshFleetHandoff(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	cfg := personalFixtureConfig()
	cfg.Topology.KernelNodes = 1
	dir := writeDeploymentFixture(t, cfg)
	want := fixtureReceipt()
	want.namespace = "tac-prod"
	writeTestFile(t, filepath.Join(dir, "services", "kernel.yaml"), "cluster_id: "+want.cluster+"\ninstallation:\n  installation_id: "+want.installation+"\n  volume_id: "+want.volumeUID+"\n")
	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	before := proto.Clone(dc.Cfg)
	kernel := proto.Clone(dc.Kernel)
	g, err := newGenerator()
	if err != nil {
		t.Fatal(err)
	}
	ch, values, err := freshFleetRender(g, dc, want)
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
	if values["kernel0"].(map[string]any)["config"] != string(dc.BootstrapYAMLs[0]) {
		t.Fatal("rewrote Kernel bootstrap")
	}
	if _, err := g.ForFreshFleet().Generate(dc.Cfg, 0, false); err == nil {
		t.Fatal("implicit conversion")
	}
	for _, tc := range []string{"wrong-volume", "changed-membership", "missing-tenant", "wrong-type", "missing-typing", "extra-seed", "missing-members", "missing-people-type", "missing-pod"} {
		t.Run(tc, func(t *testing.T) {
			d := *dc
			r := want
			k, err := protoKernel.ConfigFromBytes(dc.BootstrapYAMLs[0])
			if err != nil {
				t.Fatal(err)
			}
			switch tc {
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
			if _, _, err := freshFleetRender(g, &d, r); err == nil {
				t.Fatal("accepted incomplete handoff")
			}
		})
	}
}
