package bootstrap

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	"github.com/tacplus-dev/operator/pkg/helm"
	wrapperX509 "github.com/tacplus-dev/operator/tacplus/chassis/x509"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// deploymentFixtureConfig is a deployment, prod, with one tenant.
func deploymentFixtureConfig() *protoOperator.Config {
	return &protoOperator.Config{
		Deployment: "prod",
		Fqdn:       "prod.example.com",
		Tenants:    []string{"acme"},
		TenantIds:  map[string]string{"acme": "a1b2c3d4"},
		Topology: &protoOperator.Topology{
			KernelNodes:   2,
			GatewayNodes:  1,
			EventbusNodes: 1,
			OauthNodes:    1,
			OpaNodes:      1,
		},
	}
}

// writeDeploymentFixture writes a config dir for cfg, its crypto minted as
// init cluster mints it.
func writeDeploymentFixture(t *testing.T, cfg *protoOperator.Config) string {
	t.Helper()
	dir := t.TempDir()
	if err := GenerateCrypto(cfg, int(cfg.GetTopology().GetKernelNodes()), 0, cfg.Fqdn, "local.dev"); err != nil {
		t.Fatal(err)
	}
	if err := SaveSettings(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := SaveCrypto(dir, cfg); err != nil {
		t.Fatal(err)
	}
	servicesDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(servicesDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(servicesDir, "kernel.yaml"), []byte("{}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Every endpoint the operator writes names the service in full: a tenant
// namespace's pod resolves a short name in its own namespace, never in
// tac-<deployment>.
func TestDeploymentConfigsUseFullServiceNames(t *testing.T) {
	dc, err := BuildDeployConfigs(writeDeploymentFixture(t, deploymentFixtureConfig()))
	if err != nil {
		t.Fatal(err)
	}
	kernel, err := protoKernel.ConfigFromBytes(dc.BootstrapYAMLs[0])
	if err != nil {
		t.Fatal(err)
	}
	var members []string
	for _, m := range kernel.GetMembers() {
		members = append(members, m.GetHost())
	}
	want := []string{"kernel-0.kernel.tac-prod.svc.cluster.local", "kernel-1.kernel.tac-prod.svc.cluster.local"}
	if !slices.Equal(members, want) {
		t.Errorf("kernel members = %v, want %v", members, want)
	}
	if len(dc.PodConfigs) == 0 {
		t.Fatal("no pod config rendered")
	}
	for _, key := range []string{"gateway0", "eventbus0", "stratum-acme0", "redo0"} {
		if _, ok := dc.PodConfigs[key]; !ok {
			t.Errorf("guard: no %s config rendered", key)
		}
	}
	configs := map[string][]byte{"operator": dc.OperatorBootstrapConfig}
	for key, data := range dc.PodConfigs {
		configs[key] = data
		// Every pod advertises the full name it is reached at (tacplus#1061):
		// a short or unexpanded one resolves in no tenant namespace.
		var fields struct {
			AdvertiseHost string `yaml:"advertise_host"`
		}
		if err := yaml.Unmarshal(data, &fields); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if !strings.HasSuffix(fields.AdvertiseHost, ".svc.cluster.local") || strings.Contains(fields.AdvertiseHost, "$(") {
			t.Errorf("%s advertise_host = %q, want a cluster FQDN", key, fields.AdvertiseHost)
		}
	}
	for name, cfgYAML := range configs {
		for _, host := range want {
			if !bytes.Contains(cfgYAML, []byte("host: "+host)) {
				t.Errorf("%s config does not name kernel endpoint %s:\n%s", name, host, cfgYAML)
			}
		}
		if bytes.Contains(cfgYAML, []byte("host: kernel-0.kernel\n")) {
			t.Errorf("%s config still names a short kernel endpoint:\n%s", name, cfgYAML)
		}
	}
}

// Kernel's certificate covers the full names its clients dial, and a cert
// minted before the deployment had its namespace is reissued.
func TestKernelCertCoversFullServiceNames(t *testing.T) {
	cfg := deploymentFixtureConfig()
	if err := GenerateCrypto(cfg, 2, 0, cfg.Fqdn, "local.dev"); err != nil {
		t.Fatal(err)
	}
	for i, host := range []string{"kernel-0.kernel.tac-prod.svc.cluster.local", "kernel-1.kernel.tac-prod.svc.cluster.local"} {
		cc, err := wrapperX509.NewImmutableX509CertChain(cfg.Pki.NodeTls[i])
		if err != nil {
			t.Fatal(err)
		}
		if names := cc.Leaf().X509Certificate().DNSNames; !slices.Contains(names, host) || !slices.Contains(names, "kernel.tac-prod.svc.cluster.local") {
			t.Errorf("kernel-%d cert SANs %v lack %s", i, names, host)
		}
	}
	uri, err := KernelServiceSpiffeURI("local.dev")
	if err != nil {
		t.Fatal(err)
	}
	if KernelTLSNeedsRegeneration(cfg, 2, 0, uri) {
		t.Error("a fresh kernel cert is reissued")
	}
	moved := proto.Clone(cfg).(*protoOperator.Config)
	moved.Deployment = "dev"
	if !KernelTLSNeedsRegeneration(moved, 2, 0, uri) {
		t.Error("a kernel cert for tac-prod is kept for tac-dev")
	}
}

// Each delegate's Kubernetes matcher names the namespace its instance runs
// in: a tenant instance its tenant namespace, a shared service tac-<deployment>,
// and the operator its own service account there, operator.
func TestDelegatesMatchTheNamespaceEachInstanceRunsIn(t *testing.T) {
	withRegistry(t, registryMarking([]string{"docmanager"}, []string{"tasks"}))
	dir := t.TempDir()
	kernelPath := setupKernelYAML(t, dir, nil)
	cfg := tenantTestConfig()
	cfg.Namespace = ""
	cfg.Deployment = "prod"
	cfg.TenantIds = map[string]string{"acme": "a1b2c3d4", "beta": "b1c2d3e4"}

	if err := EnsureServiceDelegates(dir, cfg); err != nil {
		t.Fatal(err)
	}
	got := map[string][2]string{} // name|tenant -> namespace, service account
	for _, d := range loadDelegates(t, kernelPath) {
		if len(d.KubernetesServiceAccounts) != 1 {
			t.Fatalf("delegate %+v: want exactly one matcher", d)
		}
		ksa := d.KubernetesServiceAccounts[0]
		got[d.Name+"|"+d.TenantNamespace] = [2]string{ksa.KubernetesNamespace, ksa.KubernetesServiceAccount}
	}
	for key, want := range map[string][2]string{
		"docmanager|/tenants/acme": {"tac-prod-a1b2c3d4", "docmanager-acme"},
		"docmanager|/tenants/beta": {"tac-prod-b1c2d3e4", "docmanager-beta"},
		"tasks|":                   {"tac-prod", "tasks"},
		"gateway|":                 {"tac-prod", "gateway"},
		"operator|":                {"tac-prod", "operator"},
	} {
		if got[key] != want {
			t.Errorf("delegate %s matches %v, want %v", key, got[key], want)
		}
	}
}

// Kernel keeps the tid the operator rendered the tenant's namespace with.
func TestKernelBootstrapListsTenantsWithTheirTids(t *testing.T) {
	dc, err := BuildDeployConfigs(writeDeploymentFixture(t, deploymentFixtureConfig()))
	if err != nil {
		t.Fatal(err)
	}
	kernel, err := protoKernel.ConfigFromBytes(dc.BootstrapYAMLs[0])
	if err != nil {
		t.Fatal(err)
	}
	tenants := kernel.GetTenants()
	if len(tenants) != 1 || tenants[0].GetName() != "acme" || tenants[0].GetTid() != "a1b2c3d4" {
		t.Errorf("kernel tenants = %v, want acme with tid a1b2c3d4 alone", tenants)
	}
}

func TestInvalidDeploymentFailsBuild(t *testing.T) {
	cfg := deploymentFixtureConfig()
	dir := writeDeploymentFixture(t, cfg)
	bad := proto.Clone(cfg).(*protoOperator.Config)
	bad.TenantIds = nil
	if err := SaveSettings(dir, bad); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildDeployConfigs(dir); err == nil {
		t.Error("a tenant with no tid in a deployment built")
	}
}

// A tenant kernel records carries its tid to the chart.
func TestRecordTenantsCarryTheirTids(t *testing.T) {
	cfg := deploymentFixtureConfig()
	state := &protoKernel.ConfigState{Tenants: []*protoKernel.Tenant{
		{Name: "acme", Status: protoKernel.TenantStatus_TENANT_STATUS_ACTIVE, Tid: "a1b2c3d4"},
		{Name: "zeta", Status: protoKernel.TenantStatus_TENANT_STATUS_ACTIVE, Tid: "z1y2x3w4"},
	}}
	tenants, tids, err := recordTenants(cfg, state)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tenants, []string{"zeta"}) || tids["zeta"] != "z1y2x3w4" || len(tids) != 1 {
		t.Errorf("recordTenants = %v %v, want [zeta] with its tid", tenants, tids)
	}
	// In a deployment a record with no tid has no namespace to render into.
	state.Tenants[1].Tid = ""
	if tenants, _, err := recordTenants(cfg, state); err == nil || len(tenants) != 0 {
		t.Errorf("a record tenant without a tid was deployed: %v, %v", tenants, err)
	}
}

// The provider says when kernel's records were read: only then may the
// reconciler delete a tenant's namespace. Only the reader's read flag says so,
// never the shape of the state it returns: a state, empty or not, from a read
// that did not happen completes nothing.
func TestProviderReportsWhetherRecordsWereRead(t *testing.T) {
	dir := writeDeploymentFixture(t, deploymentFixtureConfig())
	zeta := &protoKernel.ConfigState{Tenants: []*protoKernel.Tenant{
		{Name: "zeta", Status: protoKernel.TenantStatus_TENANT_STATUS_ACTIVE, Tid: "z1y2x3w4"},
	}}
	for _, tc := range []struct {
		name     string
		state    *protoKernel.ConfigState
		read     bool
		complete bool
		tenants  int
	}{
		{"unread", nil, false, false, 0},
		{"unread, empty state", &protoKernel.ConfigState{}, false, false, 0},
		{"unread, with a tenant", zeta, false, false, 0},
		{"read", zeta, true, true, 1},
		// Kernel holds no tenant until the fleet lists one (none is built in,
		// kernel#142): an empty read is still a read.
		{"read, empty", &protoKernel.ConfigState{}, true, true, 0},
	} {
		sc, err := NewServiceConfigProvider(dir, func() (*protoKernel.ConfigState, bool, error) { return tc.state, tc.read, nil })(0)
		if err != nil {
			t.Fatal(err)
		}
		if sc.TenantsComplete != tc.complete || len(sc.Tenants) != tc.tenants {
			t.Errorf("%s: TenantsComplete = %v, Tenants = %v; want %v, %d", tc.name, sc.TenantsComplete, sc.Tenants, tc.complete, tc.tenants)
		}
		if tc.tenants == 1 && sc.TenantIds["zeta"] != "z1y2x3w4" {
			t.Errorf("%s: TenantIds = %v", tc.name, sc.TenantIds)
		}
	}
}

// The operator's own identity presents the projected kernel token the chart
// mounts; tacplus 2.8's chassis reads its path from the bootstrap config's
// k8s_token_file, no longer from KERNEL_K8S_TOKEN_FILE (tacplus#262).
func TestOperatorBootstrapNamesItsKernelTokenFile(t *testing.T) {
	dc, err := BuildDeployConfigs(writeDeploymentFixture(t, deploymentFixtureConfig()))
	if err != nil {
		t.Fatal(err)
	}
	want := "k8s_token_file: " + helm.KernelServiceTokenFile + "\n"
	if !bytes.Contains(dc.OperatorBootstrapConfig, []byte(want)) {
		t.Errorf("operator bootstrap config lacks %q:\n%s", want, dc.OperatorBootstrapConfig)
	}
}

// Every service the chart gives a kernel identity reads its token's path from
// its bootstrap config on tacplus 2.8, as the operator does: the chart sets no
// KERNEL_K8S_TOKEN_FILE (#17), so an image without k8s_token_file has no
// identity (tacplus#262, #78). Kernel alone has none.
func TestEveryServiceBootstrapNamesItsKernelTokenFile(t *testing.T) {
	cfg := deploymentFixtureConfig()
	cfg.Topology.AppServices = map[string]int32{"widgeter": 1}
	cfg.OptionalServices = &protoOperator.OptionalServices{Oauth: true}
	dc, err := BuildDeployConfigs(writeDeploymentFixture(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	want := "k8s_token_file: " + helm.KernelServiceTokenFile + "\n"
	seen := map[string]bool{}
	for name, v := range ServiceConfigValues(dc) {
		if strings.HasPrefix(name, "kernel") {
			continue
		}
		seen[strings.TrimRight(name, "0123456789")] = true
		if config := v.(map[string]interface{})["config"].(string); !strings.Contains(config, want) {
			t.Errorf("%s bootstrap config lacks %q:\n%s", name, want, config)
		}
	}
	for _, name := range []string{"gateway", "eventbus", "oauth", "opa", "redo", "widgeter", "stratum-acme"} {
		if !seen[name] {
			t.Errorf("no %s bootstrap config built (built: %v)", name, seen)
		}
	}
}
