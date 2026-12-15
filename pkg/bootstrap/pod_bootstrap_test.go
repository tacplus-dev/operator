// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"helm.sh/helm/v3/pkg/action"
	helmloader "helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/releaseutil"
	corev1 "k8s.io/api/core/v1"
	k8syaml "sigs.k8s.io/yaml"

	"github.com/tacplus-dev/operator/pkg/helm"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// podBootstrapFixtureConfig is deployment prod with two tenants and every
// workload kind the chart renders: kernel, the platform Deployments (gateway
// and eventbus with two replicas), each tenant's two-member Stratum, redo, a
// two-member blobstore, the optional services, a shared app service and a
// tenant-owned one (tenantecho, see withTenantOwnedRegistry).
func podBootstrapFixtureConfig() *protoOperator.Config {
	cfg := deploymentFixtureConfig()
	cfg.Tenants = []string{"acme", "beta"}
	cfg.TenantIds = map[string]string{"acme": "a1b2c3d4", "beta": "b1c2d3e4"}
	cfg.Topology.GatewayNodes = 2
	cfg.Topology.EventbusNodes = 2
	cfg.Topology.StratumMembers = 2
	cfg.Topology.BlobstoreNodes = 2
	cfg.Topology.EchoNodes = 1
	cfg.Topology.MessagingNodes = 1
	cfg.Topology.MailboxNodes = 1
	cfg.Topology.AppServices = map[string]int32{"tenantecho": 1, "widgeter": 1}
	cfg.OptionalServices = &protoOperator.OptionalServices{Blobstore: true, Echo: true, Messaging: true, Mailbox: true, Oauth: true}
	return cfg
}

// withTenantOwnedRegistry is the embedded registry with a node per name in
// tenantOwned marked tenant_owned, as tacplus emits it: the real registry
// marks none.
func withTenantOwnedRegistry(t *testing.T, tenantOwned ...string) {
	t.Helper()
	var root map[string]any
	if err := json.Unmarshal(registryJSON, &root); err != nil {
		t.Fatal(err)
	}
	children, _ := root["children"].([]any)
	for _, name := range tenantOwned {
		children = append(children, map[string]any{
			"name": name, "full_path": "services/" + name,
			"services": []any{map[string]any{
				"name": name + "Service", "package": name,
				"grpc_service": name + "." + name + "Service", "tenant_owned": true,
			}},
		})
	}
	root["children"] = children
	data, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	withRegistry(t, data)
}

// renderedChartObject is one object of a rendered chart.
type renderedChartObject struct {
	Kind, Namespace, Name, Doc string
}

// renderChartWithValues renders charts with values as apply does (a
// client-only helm dry run) and returns every object.
func renderChartWithValues(t *testing.T, charts *helm.Charts, values map[string]any) []renderedChartObject {
	t.Helper()
	buffered := make([]*helmloader.BufferedFile, 0, len(charts.Files))
	for name, data := range charts.Files {
		buffered = append(buffered, &helmloader.BufferedFile{Name: name, Data: data})
	}
	ch, err := helmloader.LoadFiles(buffered)
	if err != nil {
		t.Fatalf("loading chart: %v", err)
	}
	install := action.NewInstall(new(action.Configuration))
	install.ReleaseName = "schematic"
	install.Namespace = "default"
	install.DryRun = true
	install.ClientOnly = true
	rel, err := install.Run(ch, values)
	if err != nil {
		t.Fatalf("helm dry-run render: %v", err)
	}
	var out []renderedChartObject
	for _, doc := range releaseutil.SplitManifests(rel.Manifest) {
		var head struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
		}
		if err := k8syaml.Unmarshal([]byte(doc), &head); err != nil {
			t.Fatalf("decoding rendered manifest: %v\n%s", err, doc)
		}
		out = append(out, renderedChartObject{head.Kind, head.Metadata.Namespace, head.Metadata.Name, doc})
	}
	return out
}

// mountedConfig is the file key of the ConfigMap or Secret volume source
// selects, among objs in namespace ns.
func mountedConfig(t *testing.T, objs []renderedChartObject, ns string, src corev1.VolumeSource, key string) (string, bool) {
	t.Helper()
	kind, name := "", ""
	switch {
	case src.ConfigMap != nil:
		kind, name = "ConfigMap", src.ConfigMap.Name
	case src.Secret != nil:
		kind, name = "Secret", src.Secret.SecretName
	default:
		return "", false
	}
	for _, o := range objs {
		if o.Kind != kind || o.Namespace != ns || o.Name != name {
			continue
		}
		switch kind {
		case "ConfigMap":
			var cm corev1.ConfigMap
			if err := k8syaml.Unmarshal([]byte(o.Doc), &cm); err != nil {
				t.Fatalf("decoding ConfigMap %s/%s: %v", ns, name, err)
			}
			v, ok := cm.Data[key]
			return v, ok
		default:
			var s corev1.Secret
			if err := k8syaml.Unmarshal([]byte(o.Doc), &s); err != nil {
				t.Fatalf("decoding Secret %s/%s: %v", ns, name, err)
			}
			if v, ok := s.StringData[key]; ok {
				return v, true
			}
			v, ok := s.Data[key]
			return string(v), ok
		}
	}
	t.Errorf("no %s %s/%s rendered", kind, ns, name)
	return "", false
}

func volumeNamed(spec corev1.PodSpec, name string) (corev1.VolumeSource, bool) {
	for _, v := range spec.Volumes {
		if v.Name == name {
			return v.VolumeSource, true
		}
	}
	return corev1.VolumeSource{}, false
}

// podBootstrap is one pod a workload runs: its name, the bootstrap it mounts
// at the chassis' path, and the env it is given.
type podBootstrap struct {
	kind, namespace, workload, pod string
	bootstrap                      string
	env                            map[string]string
}

// podBootstraps resolves, for every pod of every Deployment and StatefulSet
// in objs, the bootstrap that pod reads at /etc/tacplus/bootstrap.yaml, the
// way the kubelet would: a Deployment mounts its config volume's file there; a
// StatefulSet's config-select init container copies
// /configs/config-<ordinal>/config.yaml, the volume mounted there, into the
// emptyDir the container mounts there.
func podBootstraps(t *testing.T, objs []renderedChartObject) []podBootstrap {
	t.Helper()
	const bootstrapPath = "/etc/tacplus/bootstrap.yaml"
	var out []podBootstrap
	for _, o := range objs {
		if o.Kind != "Deployment" && o.Kind != "StatefulSet" {
			continue
		}
		var w struct {
			Spec struct {
				Replicas *int32 `json:"replicas"`
				Template struct {
					Spec corev1.PodSpec `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		if err := k8syaml.Unmarshal([]byte(o.Doc), &w); err != nil {
			t.Fatalf("decoding %s %s/%s: %v", o.Kind, o.Namespace, o.Name, err)
		}
		spec := w.Spec.Template.Spec
		c := spec.Containers[0]
		env := map[string]string{}
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				env[e.Name] = e.Value
			}
		}
		var mount *corev1.VolumeMount
		for i := range c.VolumeMounts {
			if c.VolumeMounts[i].MountPath == bootstrapPath {
				mount = &c.VolumeMounts[i]
			}
		}
		if mount == nil {
			t.Errorf("%s %s/%s mounts nothing at %s", o.Kind, o.Namespace, o.Name, bootstrapPath)
			continue
		}
		replicas := int32(1)
		if w.Spec.Replicas != nil {
			replicas = *w.Spec.Replicas
		}
		if o.Kind == "Deployment" {
			if replicas != 1 {
				t.Errorf("Deployment %s/%s has %d replicas: its pods would share one name", o.Namespace, o.Name, replicas)
			}
			src, ok := volumeNamed(spec, mount.Name)
			if !ok {
				t.Errorf("Deployment %s/%s has no volume %q", o.Namespace, o.Name, mount.Name)
				continue
			}
			data, ok := mountedConfig(t, objs, o.Namespace, src, mount.SubPath)
			if !ok {
				t.Errorf("Deployment %s/%s: its config volume holds no %s", o.Namespace, o.Name, mount.SubPath)
				continue
			}
			out = append(out, podBootstrap{o.Kind, o.Namespace, o.Name, o.Name, data, env})
			continue
		}
		// A StatefulSet: the init container picks the member's config.
		var initc *corev1.Container
		for i := range spec.InitContainers {
			if spec.InitContainers[i].Name == "config-select" {
				initc = &spec.InitContainers[i]
			}
		}
		if initc == nil || !strings.Contains(strings.Join(initc.Command, " "), "cp /configs/config-${ORDINAL}/config.yaml /bootstrap/"+mount.SubPath) {
			t.Errorf("StatefulSet %s/%s: no config-select init container copying /configs/config-${ORDINAL}/config.yaml to %s", o.Namespace, o.Name, mount.SubPath)
			continue
		}
		for i := range replicas {
			pod := fmt.Sprintf("%s-%d", o.Name, i)
			var volume string
			for _, m := range initc.VolumeMounts {
				if m.MountPath == fmt.Sprintf("/configs/config-%d", i) {
					volume = m.Name
				}
			}
			src, ok := volumeNamed(spec, volume)
			if volume == "" || !ok {
				t.Errorf("StatefulSet %s/%s: member %s's config is mounted from no volume", o.Namespace, o.Name, pod)
				continue
			}
			data, ok := mountedConfig(t, objs, o.Namespace, src, "config.yaml")
			if !ok {
				t.Errorf("StatefulSet %s/%s: member %s's config volume holds no config.yaml", o.Namespace, o.Name, pod)
				continue
			}
			out = append(out, podBootstrap{o.Kind, o.Namespace, o.Name, pod, data, env})
		}
	}
	return out
}

// tacplus#1061: every chassis advertises the host of its health endpoint as
// its bootstrap's advertise_host, else a non-wildcard listen_address host,
// else its OS hostname, and reads neither SERVICE_ADVERTISE_HOST nor
// HOSTNAME. A Deployment pod's hostname is its bare name (tenantecho-alpha0),
// which kernel refuses from a tenant namespace and no tenant namespace
// resolves for a platform pod (seatrials, 2026-12-08: every tenantecho and
// doppelganger crash-looped, no tenant Stratum reached redo-0 or kernel-0).
// So every pod the chart renders mounts a bootstrap whose advertise_host is
// its cluster FQDN (a Deployment pod's own Service, a StatefulSet member's
// name under its headless Service), and the chart sets no env for it (#17); a
// StatefulSet member's instance_id is its pod name, the stable identity its
// Java chassis' per-instance consumer group is named for (<label>-<pod>, as
// POD_NAME gave it). kernel is the one exception: its
// bootstrap is a kernel.Config, which has no such field, and kernel
// registers its own address.
func TestEveryPodMountsABootstrapAdvertisingItsClusterFQDN(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho")
	dir := writeDeploymentFixture(t, podBootstrapFixtureConfig())
	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	tenantOwned, err := TenantOwnedServices()
	if err != nil {
		t.Fatal(err)
	}
	charts, err := helm.New("test", "1.2", nil, tenantOwned, nil).WithKernelConfig(dc.Kernel).Generate(dc.Cfg, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	pods := podBootstraps(t, renderChartWithValues(t, charts, ServiceConfigValues(dc)))

	seen := map[string]bool{}
	for _, p := range pods {
		id := fmt.Sprintf("%s %s/%s pod %s", p.kind, p.namespace, p.workload, p.pod)
		seen[p.pod] = true
		if p.workload == "kernel" {
			// A kernel.Config, which has no advertise_host: nothing renders one.
			if strings.Contains(p.bootstrap, "advertise_host") {
				t.Errorf("%s: kernel's bootstrap carries advertise_host", id)
			}
			continue
		}
		for _, name := range []string{"SERVICE_ADVERTISE_HOST", "HOSTNAME"} {
			if v, set := p.env[name]; set {
				t.Errorf("%s: sets %s=%s, which no chassis reads: its bootstrap's advertise_host says the host (#17)", id, name, v)
			}
		}
		// A Deployment pod's own ClusterIP Service; a StatefulSet member's
		// name under its headless Service.
		want := p.pod + "." + p.namespace + ".svc.cluster.local"
		if p.kind == "StatefulSet" {
			want = p.pod + "." + p.workload + "." + p.namespace + ".svc.cluster.local"
		}
		var fields map[string]any
		if err := yaml.Unmarshal([]byte(p.bootstrap), &fields); err != nil || fields == nil {
			t.Errorf("%s: its bootstrap is not a YAML mapping (%v):\n%s", id, err, p.bootstrap)
			continue
		}
		if p.workload == "blobstore" {
			if _, set := p.env["BLOBSTORE_PEERS"]; set {
				t.Errorf("%s: peer topology is still provided through the environment", id)
			}
			peers, _ := fields["peers"].([]any)
			if len(peers) != 2 || peers[0] != "blobstore-0.blobstore.tac-prod.svc.cluster.local:8081" || peers[1] != "blobstore-1.blobstore.tac-prod.svc.cluster.local:8081" {
				t.Errorf("%s: missing typed peer addresses in bootstrap", id)
			}
		}
		if got := fields["advertise_host"]; got != want {
			t.Errorf("%s: bootstrap advertise_host = %v, want %q", id, got, want)
		}
		got, hasID := fields["instance_id"]
		switch {
		case p.kind == "StatefulSet" && got != p.pod:
			t.Errorf("%s: bootstrap instance_id = %v, want its pod name %q", id, got, p.pod)
		case p.kind == "Deployment" && hasID:
			t.Errorf("%s: bootstrap instance_id = %v; a Deployment's is left to the chassis", id, got)
		}
	}
	for _, pod := range []string{"kernel-0", "gateway0", "gateway1", "eventbus0", "eventbus1", "opa0", "oauth0", "echo0", "messaging0", "mailbox0",
		"redo-0", "blobstore-0", "blobstore-1", "stratum-acme-0", "stratum-acme-1", "stratum-beta-1", "stratum-people-1",
		"widgeter0", "tenantecho-acme0", "tenantecho-beta0"} {
		if !seen[pod] {
			t.Errorf("guard: no pod %s rendered; have %v", pod, seen)
		}
	}
}
