package bootstrap

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// stratumTestConfig is a one-namespace fleet with two tenants, acme and beta.
func stratumTestConfig(t *testing.T) *protoOperator.Config {
	t.Helper()
	cfg := &protoOperator.Config{
		Namespace:    "schematic",
		Fqdn:         "console.example.com",
		SpiffePrefix: "local.dev",
		Tenants:      []string{"acme", "beta"},
		TenantIds:    map[string]string{"acme": "a1b2c3d4", "beta": "b1c2d3e4"},
		Topology: &protoOperator.Topology{
			KernelNodes: 1,
		},
	}
	if err := GenerateCrypto(cfg, 1, 0, cfg.Fqdn, cfg.SpiffePrefix); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// writeStratumConfigDir saves cfg to dir, with kernelYAML as services/kernel.yaml.
func writeStratumConfigDir(t *testing.T, dir string, cfg *protoOperator.Config, kernelYAML string) {
	t.Helper()
	if err := SaveSettings(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := SaveCrypto(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "services", "kernel.yaml"), []byte(kernelYAML), 0644); err != nil {
		t.Fatal(err)
	}
}

// stratumConfigs saves cfg to dir and returns the bootstrap config under every
// values key, from both paths that feed the chart: the reconciler's
// (ServiceConfigValues) and `apply --bundle`'s (BundleServiceValues). They must
// agree, so a mismatch fails here.
func stratumConfigs(t *testing.T, dir string, cfg *protoOperator.Config) map[string]string {
	t.Helper()
	writeStratumConfigDir(t, dir, cfg, "{}\n")
	return configValuesIn(t, dir)
}

// configValuesIn is stratumConfigs for a config dir already written.
func configValuesIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := BuildBundle(dir)
	if err != nil {
		t.Fatal(err)
	}
	fromBundle := BundleServiceValues(bundle)

	out := map[string]string{}
	for key, v := range ServiceConfigValues(dc) {
		got, _ := v.(map[string]interface{})["config"].(string)
		want, _ := fromBundle[key].(map[string]interface{})["config"].(string)
		if got != want {
			t.Errorf("%s: ServiceConfigValues and BundleServiceValues disagree", key)
		}
		out[key] = got
	}
	return out
}

// bootstrapTenants returns kernel's bootstrap tenants, by name, from dc's first
// kernel bootstrap.
func bootstrapTenants(t *testing.T, dc *DeployConfigs) map[string]*protoKernel.BootstrapTenant {
	t.Helper()
	kernel, err := protoKernel.ConfigFromBytes(dc.BootstrapYAMLs[0])
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*protoKernel.BootstrapTenant{}
	for _, bt := range kernel.GetTenants() {
		out[bt.GetName()] = bt
	}
	return out
}

// Each tenant's Stratum gets its bootstrap under its own instance,
// stratum-<tenant>, one per member as kernel's are (stratum-<tenant>0, ...):
// every listed tenant but restore, and people. There is no shared stratum, and
// no search members.
func TestEveryTenantsStratumGetsItsBootstrap(t *testing.T) {
	cfg := stratumTestConfig(t)
	cfg.Tenants = append(cfg.Tenants, "restore")
	configs := stratumConfigs(t, t.TempDir(), cfg)
	for _, key := range []string{"stratum-acme0", "stratum-beta0", "stratum-people0"} {
		if configs[key] == "" {
			t.Errorf("no %s bootstrap", key)
		}
	}
	for _, key := range []string{"stratum", "stratum-acme", "stratum-search", "stratum-restore", "stratum-restore0"} {
		if _, ok := configs[key]; ok {
			t.Errorf("a %s bootstrap is rendered", key)
		}
	}
}

// stratum declares spec.member_port (tacplus#212), so its generated
// ServiceManager refuses to start without grpcconfig.member_port: on seatrials
// (2026-11-27) every stratum pod ended "grpcconfig.member_port.listen_address
// and target_address are required". Every tenant's Stratum bootstrap carries
// it: the member port on the port the chart exposes and the seed_members name,
// Hazelcast behind it on loopback. Nothing of the old shared cluster's
// (disk_persistence) is left.
func TestStratumBootstrapCarriesMemberPort(t *testing.T) {
	configs := stratumConfigs(t, t.TempDir(), stratumTestConfig(t))
	for _, key := range []string{"stratum-acme0", "stratum-beta0", "stratum-people0"} {
		var fields map[string]any
		if err := yaml.Unmarshal([]byte(configs[key]), &fields); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{
			"listen_address": map[string]any{"host": "0.0.0.0", "port": 5001},
			"target_address": map[string]any{"host": "127.0.0.1", "port": 5701},
		}
		if got := fields["member_port"]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s member_port = %v, want %v", key, got, want)
		}
		if _, ok := fields["disk_persistence"]; ok {
			t.Errorf("%s carries disk_persistence", key)
		}
	}
}

// Stratum's Java chassis advertises its bootstrap's listen_address.host in
// its health, and its hostname when that is 0.0.0.0: a StatefulSet pod's
// hostname is bare (stratum-alpha-0), and kernel refuses a host that is not an
// IP or an FQDN. On seatrials (2026-11-29, #61) every tenant's Stratum died at
// its first health publish of it. Each member's bootstrap names the member
// itself, under its headless Service, as its seed does; its gRPC server binds
// the port on every address all the same.
func TestStratumBootstrapAdvertisesItsMember(t *testing.T) {
	cfg := deploymentFixtureConfig()
	cfg.Topology.StratumMembers = 3
	configs := configValuesIn(t, writeDeploymentFixture(t, cfg))
	for key, host := range map[string]string{
		"stratum-acme0":   "stratum-acme-0.stratum-acme.tac-prod-a1b2c3d4.svc.cluster.local",
		"stratum-acme1":   "stratum-acme-1.stratum-acme.tac-prod-a1b2c3d4.svc.cluster.local",
		"stratum-acme2":   "stratum-acme-2.stratum-acme.tac-prod-a1b2c3d4.svc.cluster.local",
		"stratum-people0": "stratum-people-0.stratum-people.tac-prod-00000001.svc.cluster.local",
		"stratum-people1": "stratum-people-1.stratum-people.tac-prod-00000001.svc.cluster.local",
		"stratum-people2": "stratum-people-2.stratum-people.tac-prod-00000001.svc.cluster.local",
	} {
		var fields map[string]any
		if err := yaml.Unmarshal([]byte(configs[key]), &fields); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"host": host, "port": 8443}
		if got := fields["listen_address"]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s listen_address = %v, want %v", key, got, want)
		}
		// tacplus#1061: the chassis advertises advertise_host, and the Java
		// consumer group is named for instance_id, the member's pod name.
		if got := fields["advertise_host"]; got != host {
			t.Errorf("%s advertise_host = %v, want %q", key, got, host)
		}
		if got, want := fields["instance_id"], strings.SplitN(host, ".", 2)[0]; got != want {
			t.Errorf("%s instance_id = %v, want %q", key, got, want)
		}
	}
	if _, ok := configs["stratum-acme3"]; ok {
		t.Error("a bootstrap for a fourth member of three")
	}
}

// eventbus is Java too: with the shared bootstrap's 0.0.0.0 it advertised its
// pod's hostname, eventbus0, which resolves in the platform namespace alone,
// and every tenant's tenantecho failed to reach it (seatrials deploy AB, #61).
// Each replica's bootstrap names its own ClusterIP Service in full.
func TestEventbusBootstrapAdvertisesItsReplica(t *testing.T) {
	cfg := deploymentFixtureConfig()
	cfg.Topology.EventbusNodes = 2
	configs := configValuesIn(t, writeDeploymentFixture(t, cfg))
	for key, host := range map[string]string{
		"eventbus0": "eventbus0.tac-prod.svc.cluster.local",
		"eventbus1": "eventbus1.tac-prod.svc.cluster.local",
	} {
		var fields map[string]any
		if err := yaml.Unmarshal([]byte(configs[key]), &fields); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"host": host, "port": 8443}
		if got := fields["listen_address"]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s listen_address = %v, want %v", key, got, want)
		}
		// tacplus#1061: the chassis advertises advertise_host. A Deployment's
		// pod leaves instance_id to its chassis.
		if got := fields["advertise_host"]; got != host {
			t.Errorf("%s advertise_host = %v, want %q", key, got, host)
		}
		if got, ok := fields["instance_id"]; ok {
			t.Errorf("%s instance_id = %v, want none", key, got)
		}
	}
	for _, key := range []string{"eventbus", "eventbus2"} {
		if _, ok := configs[key]; ok {
			t.Errorf("a %s bootstrap is rendered", key)
		}
	}
}

// Option B (Jody, 2026-11-03; kernel#34): each tenant's Stratum seed members
// are state the operator derives, delivered through kernel's bootstrap
// tenants, which kernel writes into the tenant's TenantConfig.stratum at every
// boot. In a deployment every member is named in full, in its tenant's
// namespace; people is listed for its seeds alone (no tid: kernel has its
// record), and restore, which has no Stratum, not at all.
func TestBootstrapTenantsCarryEachTenantsStratumSeeds(t *testing.T) {
	cfg := deploymentFixtureConfig()
	cfg.Tenants = []string{"acme", "beta", "restore"}
	cfg.TenantIds = map[string]string{"acme": "a1b2c3d4", "beta": "b1c2d3e4"}
	cfg.Topology.StratumMembers = 3
	dc, err := BuildDeployConfigs(writeDeploymentFixture(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	got := bootstrapTenants(t, dc)
	want := map[string]struct {
		tid   string
		seeds []string
	}{
		"acme": {"a1b2c3d4", []string{
			"stratum-acme-0.stratum-acme.tac-prod-a1b2c3d4.svc.cluster.local:5001",
			"stratum-acme-1.stratum-acme.tac-prod-a1b2c3d4.svc.cluster.local:5001",
			"stratum-acme-2.stratum-acme.tac-prod-a1b2c3d4.svc.cluster.local:5001",
		}},
		"beta": {"b1c2d3e4", []string{
			"stratum-beta-0.stratum-beta.tac-prod-b1c2d3e4.svc.cluster.local:5001",
			"stratum-beta-1.stratum-beta.tac-prod-b1c2d3e4.svc.cluster.local:5001",
			"stratum-beta-2.stratum-beta.tac-prod-b1c2d3e4.svc.cluster.local:5001",
		}},
		"people": {"", []string{
			"stratum-people-0.stratum-people.tac-prod-00000001.svc.cluster.local:5001",
			"stratum-people-1.stratum-people.tac-prod-00000001.svc.cluster.local:5001",
			"stratum-people-2.stratum-people.tac-prod-00000001.svc.cluster.local:5001",
		}},
	}
	if len(got) != len(want) {
		t.Errorf("bootstrap tenants = %v, want %d", got, len(want))
	}
	for name, w := range want {
		bt, ok := got[name]
		if !ok {
			t.Errorf("no bootstrap tenant %q", name)
			continue
		}
		if bt.GetTid() != w.tid {
			t.Errorf("%s tid = %q, want %q", name, bt.GetTid(), w.tid)
		}
		if !slices.Equal(bt.GetStratumSeedMembers(), w.seeds) {
			t.Errorf("%s stratum_seed_members = %v, want %v", name, bt.GetStratumSeedMembers(), w.seeds)
		}
	}
	if _, ok := got["restore"]; ok {
		t.Error("restore is a bootstrap tenant: it has no Stratum, and kernel refuses it")
	}
}

// In the one-namespace layout every tenant's Stratum is in that namespace,
// named for its tenant. Bootstrap still binds each tenant to its immutable ID.
func TestBootstrapTenantsCarryStratumSeedsInTheOneNamespace(t *testing.T) {
	dir := t.TempDir()
	cfg := stratumTestConfig(t)
	writeStratumConfigDir(t, dir, cfg, "{}\n")
	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := bootstrapTenants(t, dc)
	for _, name := range []string{"acme", "beta", "people"} {
		bt, ok := got[name]
		if !ok {
			t.Errorf("no bootstrap tenant %q", name)
			continue
		}
		if want := cfg.GetTenantIds()[name]; bt.GetTid() != want {
			t.Errorf("%s tid = %q, want %q", name, bt.GetTid(), want)
		}
		var want []string
		for i := range 3 {
			want = append(want, fmt.Sprintf("stratum-%s-%d.stratum-%s.schematic.svc.cluster.local:5001", name, i, name))
		}
		if !slices.Equal(bt.GetStratumSeedMembers(), want) {
			t.Errorf("%s stratum_seed_members = %v, want %v", name, bt.GetStratumSeedMembers(), want)
		}
	}
}

// topology.stratum_members is 3 to 64: Stratum refuses fewer than 3 members
// with W = 2 (stratum#87), and kernel carries at most 64 seed members a
// tenant. 0 is unset, which is 3.
func TestStratumMembersOutOfRangeIsRefused(t *testing.T) {
	for _, n := range []int32{-1, 1, 2, 65} {
		cfg := deploymentFixtureConfig()
		cfg.Topology.StratumMembers = n
		_, err := BuildDeployConfigs(writeDeploymentFixture(t, cfg))
		if err == nil || !strings.Contains(err.Error(), "stratum_members") {
			t.Errorf("stratum_members %d: err = %v, want it refused", n, err)
		}
	}
}
