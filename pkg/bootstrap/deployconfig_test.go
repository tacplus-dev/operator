package bootstrap

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/tacplus-dev/operator/pkg/reconciler"
	wrapperX509 "github.com/tacplus-dev/operator/tacplus/chassis/x509"
	protoGateway "github.com/tacplus-dev/operator/tacplus/types/services/gateway"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	protoHost "github.com/tacplus-dev/operator/tacplus/types/sys/host"
	protoTokenRequest "github.com/tacplus-dev/operator/tacplus/types/sys/tokenrequest"
)

func TestApplyServiceDefaultsSetsRequiredGrpcFields(t *testing.T) {
	fields := map[string]any{}

	applyServiceDefaults(fields)

	if got := fields["max_request_size"]; got != int64(10*1024*1024) {
		t.Fatalf("max_request_size = %v, want 10485760", got)
	}
	if got := fields["request_timeout_seconds"]; got != int64(30) {
		t.Fatalf("request_timeout_seconds = %v, want 30", got)
	}
	if got := fields["shutdown_timeout_seconds"]; got != int64(30) {
		t.Fatalf("shutdown_timeout_seconds = %v, want 30", got)
	}
	listen, ok := fields["listen_address"].(map[string]any)
	if !ok {
		t.Fatalf("listen_address = %T, want map[string]any", fields["listen_address"])
	}
	if listen["host"] != "0.0.0.0" || listen["port"] != int64(8443) {
		t.Fatalf("listen_address = %#v, want 0.0.0.0:8443", listen)
	}
	if fields["logger"] == nil {
		t.Fatal("logger default was not set")
	}
}

func TestBuildBackendFieldsEmitsCanonicalSpiffeConfig(t *testing.T) {
	certChain, err := GenerateTLSCertChain()
	if err != nil {
		t.Fatal(err)
	}

	fields, err := BuildBackendFields(
		certChain.Chain,
		nil,
		[]*protoHost.Host{{Host: "kernel-0.kernel", Port: 5000}},
		"local.dev",
		"aws/us-east-1/cluster-a",
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := fields["spiffe_prefix"]; ok {
		t.Fatalf("spiffe_prefix should not be emitted: %#v", fields["spiffe_prefix"])
	}
	if _, ok := fields["private_key"]; ok {
		t.Fatalf("private_key should not be emitted: %#v", fields["private_key"])
	}
	if got := fields["spiffe_trust_domain"]; got != "local.dev" {
		t.Fatalf("spiffe_trust_domain = %v, want local.dev", got)
	}
	if got := fields["location_path"]; got != "aws/us-east-1/cluster-a" {
		t.Fatalf("location_path = %v, want aws/us-east-1/cluster-a", got)
	}
}

func TestBuildKernelConfigAddsKubernetesServiceAccountMatchers(t *testing.T) {
	dir := t.TempDir()
	if err := SaveSettings(dir, &protoOperator.Config{Namespace: "workloads"}); err != nil {
		t.Fatal(err)
	}
	servicesDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(servicesDir, 0755); err != nil {
		t.Fatal(err)
	}
	kernelYAML := []byte(`delegates:
- name: opa
  authorized_services: [opa]
- name: external-client
  authorized_services: [gateway]
`)
	if err := os.WriteFile(filepath.Join(servicesDir, "kernel.yaml"), kernelYAML, 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := BuildKernelConfigProto(dir)
	if err != nil {
		t.Fatal(err)
	}

	opa := findDelegate(t, cfg.Delegates, "opa")
	if len(opa.KubernetesServiceAccounts) != 1 {
		t.Fatalf("opa KubernetesServiceAccounts = %d, want 1", len(opa.KubernetesServiceAccounts))
	}
	if got := opa.KubernetesServiceAccounts[0].GetKubernetesNamespace(); got != "workloads" {
		t.Fatalf("opa Kubernetes namespace = %q, want workloads", got)
	}
	if got := opa.KubernetesServiceAccounts[0].GetKubernetesServiceAccount(); got != "opa" {
		t.Fatalf("opa Kubernetes service account = %q, want opa", got)
	}
	external := findDelegate(t, cfg.Delegates, "external-client")
	if len(external.KubernetesServiceAccounts) != 0 {
		t.Fatalf("external-client should not get a default Kubernetes matcher: %#v", external.KubernetesServiceAccounts)
	}
}

// TestBuildKernelConfigRendersAuthBrokerKinds pins the rendered side of the
// round trip: auth_broker_kinds in kernel.yaml must reach the kernel Config
// proto the operator emits to the bundle Secret. Preserving the field in
// SourceDelegate is not enough — when the renderer dropped it, kernel saw a
// broker with no kinds and refused every MintUserToken, breaking oauth login.
func TestBuildKernelConfigRendersAuthBrokerKinds(t *testing.T) {
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(servicesDir, 0755); err != nil {
		t.Fatal(err)
	}
	kernelYAML := []byte(`delegates:
- name: oauth
  authorized_services: [kernel]
  auth_broker_kinds: [idp]
- name: external-client
  authorized_services: [gateway]
`)
	if err := os.WriteFile(filepath.Join(servicesDir, "kernel.yaml"), kernelYAML, 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := BuildKernelConfigProto(dir)
	if err != nil {
		t.Fatal(err)
	}

	oauth := findDelegate(t, cfg.Delegates, "oauth")
	want := []protoTokenRequest.AuthBrokerKind{protoTokenRequest.AuthBrokerKind_AUTH_BROKER_KIND_IDP}
	if len(oauth.AuthBrokerKinds) != len(want) || oauth.AuthBrokerKinds[0] != want[0] {
		t.Fatalf("oauth AuthBrokerKinds = %v, want %v", oauth.AuthBrokerKinds, want)
	}
	external := findDelegate(t, cfg.Delegates, "external-client")
	if len(external.AuthBrokerKinds) != 0 {
		t.Fatalf("external-client AuthBrokerKinds = %v, want none", external.AuthBrokerKinds)
	}
}

func TestBuildKernelConfigCarriesDelegationGrants(t *testing.T) {
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(servicesDir, 0755); err != nil {
		t.Fatal(err)
	}
	kernelYAML := []byte(`delegates:
- name: tasks
  authorized_services: [tasks, kernel, eventbus]
grants:
- id: delegation-proof-positive
  delegate_name: tasks
  subject: spiffe://local.dev/tenants/drpepper/prod/users/joeuser
  authorized_scope:
    grants: [TASKS_ANY]
    principal_scope: PRINCIPAL_SCOPE_SELF_ONLY
  claims:
    origin_iss: https://keycloak.example/realms/drpepper
    groups: [prod]
  created_at_ms: 123
  expires_at_ms: 456
`)
	if err := os.WriteFile(filepath.Join(servicesDir, "kernel.yaml"), kernelYAML, 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := BuildKernelConfigProto(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Grants) != 1 {
		t.Fatalf("Grants = %d, want 1", len(cfg.Grants))
	}
	grant := cfg.Grants[0]
	if grant.GetId() != "delegation-proof-positive" {
		t.Fatalf("grant id = %q", grant.GetId())
	}
	if grant.GetDelegateName() != "tasks" {
		t.Fatalf("grant delegate = %q", grant.GetDelegateName())
	}
	if grant.GetSubject() != "spiffe://local.dev/tenants/drpepper/prod/users/joeuser" {
		t.Fatalf("grant subject = %q", grant.GetSubject())
	}
	if got := grant.GetAuthorizedScope().GetGrants(); len(got) != 1 || got[0] != "TASKS_ANY" {
		t.Fatalf("grant authorized_scope.grants = %#v, want [TASKS_ANY]", got)
	}
	if got := grant.GetAuthorizedScope().GetPrincipalScope(); got != "PRINCIPAL_SCOPE_SELF_ONLY" {
		t.Fatalf("grant principal_scope = %q", got)
	}
	if got := grant.GetClaims().GetFields()["origin_iss"].GetStringValue(); got != "https://keycloak.example/realms/drpepper" {
		t.Fatalf("grant claims.origin_iss = %q", got)
	}
	if got := grant.GetClaims().GetFields()["groups"].GetListValue().GetValues()[0].GetStringValue(); got != "prod" {
		t.Fatalf("grant claims.groups[0] = %q", got)
	}
	if grant.GetCreatedAtMs() != 123 || grant.GetExpiresAtMs() != 456 {
		t.Fatalf("grant timestamps = %d/%d, want 123/456", grant.GetCreatedAtMs(), grant.GetExpiresAtMs())
	}
}

func TestKernelServiceSpiffeURIIsCanonical(t *testing.T) {
	got, err := KernelServiceSpiffeURI("local.dev")
	if err != nil {
		t.Fatal(err)
	}
	if got != "spiffe://local.dev/system/services/kernel" {
		t.Fatalf("KernelServiceSpiffeURI = %q, want canonical kernel service URI", got)
	}
}

func TestKernelTLSNeedsRegenerationForLegacySpiffeSAN(t *testing.T) {
	cfg := &protoOperator.Config{Pki: &protoOperator.PKI{}}
	caKey, caCert, err := GenerateRootCA(cfg)
	if err != nil {
		t.Fatal(err)
	}
	legacyChain, err := generateSignedCertChain(
		caKey,
		caCert,
		[]string{"kernel-0", "kernel0", "kernel-0.kernel", "kernel"},
		"spiffe://local/dev/kernel",
	)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Pki.NodeTls = append(cfg.Pki.NodeTls, legacyChain)

	canonical, err := KernelServiceSpiffeURI("local.dev")
	if err != nil {
		t.Fatal(err)
	}
	if !KernelTLSNeedsRegeneration(cfg, 1, 0, canonical) {
		t.Fatal("legacy kernel SPIFFE SAN should require TLS regeneration")
	}
}

func TestKernelTLSNeedsRegenerationAcceptsCanonicalSpiffeSAN(t *testing.T) {
	cfg := &protoOperator.Config{}
	if err := GenerateCrypto(cfg, 1, 0, "console.schematic.io", "local.dev"); err != nil {
		t.Fatal(err)
	}
	canonical, err := KernelServiceSpiffeURI("local.dev")
	if err != nil {
		t.Fatal(err)
	}
	if KernelTLSNeedsRegeneration(cfg, 1, 0, canonical) {
		t.Fatal("canonical kernel SPIFFE SAN should not require TLS regeneration")
	}
}

func TestGenerateCryptoPreservesExistingClusterCA(t *testing.T) {
	cfg := &protoOperator.Config{}
	if err := GenerateCrypto(cfg, 1, 0, "console.schematic.io", "local.dev"); err != nil {
		t.Fatal(err)
	}
	clusterCertID := cfg.Pki.ClusterCa.Chain[0].Id
	clusterKeyID := cfg.Pki.ClusterCa.Key.Id

	if err := GenerateCrypto(cfg, 1, 0, "console.schematic.io", "local.dev"); err != nil {
		t.Fatal(err)
	}

	if got := cfg.Pki.ClusterCa.Chain[0].Id; got != clusterCertID {
		t.Fatalf("cluster CA cert id changed from %q to %q", clusterCertID, got)
	}
	if got := cfg.Pki.ClusterCa.Key.Id; got != clusterKeyID {
		t.Fatalf("cluster CA key id changed from %q to %q", clusterKeyID, got)
	}
}

// TestBundleServiceValuesCarriesNonEmptyKernelAndServiceConfigs verifies that
// BundleServiceValues translates bootstrap0..N keys to kernel0..N and that all
// enabled services carry non-empty config values — the bug that caused pods to
// start with empty configs in bundle-apply mode.
func TestBundleServiceValuesCarriesNonEmptyKernelAndServiceConfigs(t *testing.T) {
	dir := t.TempDir()
	cfg := &protoOperator.Config{
		Namespace:    "schematic",
		Fqdn:         "console.example.com",
		SpiffePrefix: "local.dev",
		Topology: &protoOperator.Topology{
			KernelNodes:   2,
			GatewayNodes:  1,
			EventbusNodes: 1,
			OauthNodes:    1,
			OpaNodes:      1,
		},
	}
	if err := GenerateCrypto(cfg, 2, 0, cfg.Fqdn, cfg.SpiffePrefix); err != nil {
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

	bundle, err := BuildBundle(dir)
	if err != nil {
		t.Fatal(err)
	}

	for name, serviceYAML := range bundle.Services {
		if strings.Contains(serviceYAML, "private_key:") {
			t.Fatalf("bundle service %s contains private_key:\n%s", name, serviceYAML)
		}
	}

	// Verify raw bundle has bootstrap0/bootstrap1 keys.
	if _, ok := bundle.Services["bootstrap0"]; !ok {
		t.Fatalf("bundle.Services missing bootstrap0: keys = %v", bundleKeys(bundle))
	}
	if _, ok := bundle.Services["bootstrap1"]; !ok {
		t.Fatalf("bundle.Services missing bootstrap1: keys = %v", bundleKeys(bundle))
	}

	vals := BundleServiceValues(bundle)

	// Kernel per-replica configs must be keyed as kernelN, not bootstrapN.
	for i := range 2 {
		key := fmt.Sprintf("kernel%d", i)
		entry, ok := vals[key].(map[string]interface{})
		if !ok {
			t.Fatalf("BundleServiceValues missing %s: keys = %v", key, valKeys(vals))
		}
		cfg, _ := entry["config"].(string)
		if cfg == "" {
			t.Fatalf("%s.config is empty", key)
		}
		if !strings.Contains(cfg, "cluster_name") {
			t.Fatalf("%s.config does not look like a kernel config:\n%s", key, cfg)
		}
		var fields map[string]any
		if err := yaml.Unmarshal([]byte(cfg), &fields); err != nil {
			t.Fatal(err)
		}
		if got := fields["k8s_service_account_audience"]; got != protoKernel.DefaultK8sServiceAccountAudience {
			t.Fatalf("%s projected token audience = %v, want %q", key, got, protoKernel.DefaultK8sServiceAccountAudience)
		}
	}
	// bootstrapN keys must not leak into values.
	for _, bad := range []string{"bootstrap0", "bootstrap1"} {
		if _, ok := vals[bad]; ok {
			t.Fatalf("BundleServiceValues must not contain %s — should be translated to kernelN", bad)
		}
	}

	// Per-pod configs must be present and non-empty.
	for _, svc := range []string{"gateway0", "eventbus0", "oauth0", "opa0"} {
		entry, ok := vals[svc].(map[string]interface{})
		if !ok {
			t.Fatalf("BundleServiceValues missing %s: keys = %v", svc, valKeys(vals))
		}
		cfg, _ := entry["config"].(string)
		if cfg == "" {
			t.Fatalf("%s.config is empty", svc)
		}
	}

	// Compare with ServiceConfigValues to ensure parity.
	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	scv := ServiceConfigValues(dc)
	for key := range scv {
		if _, ok := vals[key]; !ok {
			t.Errorf("ServiceConfigValues has key %q but BundleServiceValues does not", key)
		}
	}
}

func bundleKeys(b *Bundle) []string {
	keys := make([]string, 0, len(b.Services))
	for k := range b.Services {
		keys = append(keys, k)
	}
	return keys
}

func valKeys(vals map[string]interface{}) []string {
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	return keys
}

func findDelegate(t *testing.T, delegates []*protoKernel.Delegate, name string) *protoKernel.Delegate {
	t.Helper()
	for _, delegate := range delegates {
		if delegate.GetName() == name {
			return delegate
		}
	}
	t.Fatalf("delegate %q not found", name)
	return nil
}

func TestGenerateKernelTLSPreservesClusterCAAndSigningCA(t *testing.T) {
	cfg := &protoOperator.Config{}
	if err := GenerateCrypto(cfg, 2, 0, "console.schematic.io", "local.dev"); err != nil {
		t.Fatal(err)
	}
	clusterCertID := cfg.Pki.ClusterCa.Chain[0].Id
	clusterKeyID := cfg.Pki.ClusterCa.Key.Id
	signingCertID := cfg.Pki.NodeSigningCa[0].Chain[0].Id
	signingKeyID := cfg.Pki.NodeSigningCa[0].Key.Id
	oldLeafID := cfg.Pki.NodeTls[0].Chain[0].Id

	if err := GenerateKernelTLS(cfg, 2, 0, "console.schematic.io", "local.dev"); err != nil {
		t.Fatal(err)
	}

	if got := cfg.Pki.ClusterCa.Chain[0].Id; got != clusterCertID {
		t.Fatalf("cluster CA cert id changed from %q to %q", clusterCertID, got)
	}
	if got := cfg.Pki.ClusterCa.Key.Id; got != clusterKeyID {
		t.Fatalf("cluster CA key id changed from %q to %q", clusterKeyID, got)
	}
	if got := cfg.Pki.NodeSigningCa[0].Chain[0].Id; got != signingCertID {
		t.Fatalf("node signing cert id changed from %q to %q", signingCertID, got)
	}
	if got := cfg.Pki.NodeSigningCa[0].Key.Id; got != signingKeyID {
		t.Fatalf("node signing key id changed from %q to %q", signingKeyID, got)
	}
	if got := cfg.Pki.NodeTls[0].Chain[0].Id; got == oldLeafID {
		t.Fatalf("kernel TLS leaf id did not change: %q", got)
	}
	if got := cfg.Pki.NodeTls[0].Chain[1].Base64; got != cfg.Pki.ClusterCa.Chain[0].Base64 {
		t.Fatalf("kernel TLS chain issuer cert does not match preserved cluster CA %q", clusterCertID)
	}
	canonical, err := KernelServiceSpiffeURI("local.dev")
	if err != nil {
		t.Fatal(err)
	}
	if !certChainHasURI(cfg.Pki.NodeTls[0], canonical) {
		t.Fatalf("regenerated kernel TLS cert missing canonical SPIFFE URI %q", canonical)
	}
}

func TestReadOnlyConfigWriteErrorMatchesWrappedEROFSError(t *testing.T) {
	err := fmt.Errorf("saving crypto: %w", &os.PathError{
		Op:   "open",
		Path: "/config/crypto.yaml",
		Err:  syscall.EROFS,
	})
	if !isReadOnlyConfigWriteError(err) {
		t.Fatal("wrapped EROFS error should be treated as read-only config write")
	}
	if isReadOnlyConfigWriteError(fmt.Errorf("saving crypto: disk full")) {
		t.Fatal("unrelated save errors must not be treated as read-only config writes")
	}
}

func TestGatewayExternalTLSProvisionedAfterGenerate(t *testing.T) {
	dir := t.TempDir()
	cfg := &protoOperator.Config{
		Namespace:    "schematic",
		Fqdn:         "schematic.localtest.me",
		SpiffePrefix: "local.dev",
		Topology: &protoOperator.Topology{
			KernelNodes:   1,
			GatewayNodes:  1,
			EventbusNodes: 1,
		},
	}
	if err := GenerateCrypto(cfg, 1, 0, cfg.Fqdn, cfg.SpiffePrefix); err != nil {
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
	if err := os.WriteFile(filepath.Join(servicesDir, "gateway.yaml"), []byte("{}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Verify gateway config has external_tls_mode set.
	gwCfg := string(dc.PodConfigs["gateway0"])
	if !strings.Contains(gwCfg, "external_tls_mode: EXTERNAL_TLS_MODE_CERT_CHAIN") {
		t.Fatalf("gateway config missing external_tls_mode CERT_CHAIN:\n%s", gwCfg)
	}

	// Verify hostnames from FQDN.
	if !strings.Contains(gwCfg, "schematic.localtest.me") {
		t.Fatalf("gateway config missing FQDN hostname:\n%s", gwCfg)
	}

	// Verify cert and key are present.
	if !strings.Contains(gwCfg, "external_cert_pem:") {
		t.Fatalf("gateway config missing external_cert_pem:\n%s", gwCfg)
	}
	if !strings.Contains(gwCfg, "external_key_pem:") {
		t.Fatalf("gateway config missing external_key_pem:\n%s", gwCfg)
	}
	if !strings.Contains(gwCfg, "BEGIN CERTIFICATE") {
		t.Fatalf("gateway config external_cert_pem not PEM:\n%s", gwCfg)
	}
	if !strings.Contains(gwCfg, "PRIVATE KEY") {
		t.Fatalf("gateway config external_key_pem not PEM:\n%s", gwCfg)
	}

	// Verify root_ca is present.
	if !strings.Contains(gwCfg, "root_ca:") {
		t.Fatalf("gateway config missing root_ca:\n%s", gwCfg)
	}
}

func TestGatewayExternalTLSIdempotent(t *testing.T) {
	cfg := &protoOperator.Config{}
	if err := GenerateCrypto(cfg, 1, 0, "schematic.localtest.me", "local.dev"); err != nil {
		t.Fatal(err)
	}

	// First generation.
	generated, err := EnsureGatewayExternalTLS(cfg, "schematic.localtest.me")
	if err != nil {
		t.Fatal(err)
	}
	if !generated {
		t.Fatal("first call should generate a cert")
	}
	firstCertID := cfg.Pki.EdgeTls[0].Chain[0].Id
	firstKeyID := cfg.Pki.EdgeTls[0].Key.Id

	// Second generation — should be idempotent.
	generated, err = EnsureGatewayExternalTLS(cfg, "schematic.localtest.me")
	if err != nil {
		t.Fatal(err)
	}
	if generated {
		t.Fatal("second call should skip (idempotent)")
	}
	if got := cfg.Pki.EdgeTls[0].Chain[0].Id; got != firstCertID {
		t.Fatalf("cert id changed from %q to %q on idempotent run", firstCertID, got)
	}
	if got := cfg.Pki.EdgeTls[0].Key.Id; got != firstKeyID {
		t.Fatalf("key id changed from %q to %q on idempotent run", firstKeyID, got)
	}
}

func TestGatewayExternalTLSCertHasFQDNAndLocalhost(t *testing.T) {
	cfg := &protoOperator.Config{}
	if err := GenerateCrypto(cfg, 1, 0, "schematic.localtest.me", "local.dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureGatewayExternalTLS(cfg, "schematic.localtest.me"); err != nil {
		t.Fatal(err)
	}

	cc, err := wrapperX509.NewImmutableX509CertChain(cfg.Pki.EdgeTls[0])
	if err != nil {
		t.Fatal(err)
	}
	cert := cc.Leaf().X509Certificate()

	hasFQDN := false
	hasLocalhost := false
	for _, dns := range cert.DNSNames {
		if dns == "schematic.localtest.me" {
			hasFQDN = true
		}
		if dns == "localhost" {
			hasLocalhost = true
		}
	}
	if !hasFQDN {
		t.Fatalf("gateway external TLS cert missing FQDN SAN: %v", cert.DNSNames)
	}
	if !hasLocalhost {
		t.Fatalf("gateway external TLS cert missing localhost SAN: %v", cert.DNSNames)
	}
}

func TestGatewayExternalTLSPEMExtraction(t *testing.T) {
	cfg := &protoOperator.Config{}
	if err := GenerateCrypto(cfg, 1, 0, "schematic.localtest.me", "local.dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureGatewayExternalTLS(cfg, "schematic.localtest.me"); err != nil {
		t.Fatal(err)
	}

	certPEM, keyPEM, err := GatewayExternalTLSPEM(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(certPEM, "BEGIN CERTIFICATE") {
		t.Fatalf("certPEM does not contain PEM certificate:\n%s", certPEM)
	}
	if !strings.Contains(keyPEM, "PRIVATE KEY") {
		t.Fatalf("keyPEM does not contain PEM private key:\n%s", keyPEM)
	}
}

// extra_hostnames adds public names alongside fqdn. The gateway's
// external_hostnames must carry all of them, fqdn first, while the OIDC issuer
// stays fqdn.
func TestExtraHostnamesReachGateway(t *testing.T) {
	dir := t.TempDir()
	cfg := &protoOperator.Config{
		Namespace:      "cavalier",
		Fqdn:           "console.example.net",
		ExtraHostnames: []string{"console.example.org"},
		Port:           443,
		SpiffePrefix:   "local.dev",
		Topology: &protoOperator.Topology{
			KernelNodes:   1,
			GatewayNodes:  1,
			EventbusNodes: 1,
		},
	}
	if err := GenerateCrypto(cfg, 1, 0, cfg.Fqdn, cfg.SpiffePrefix); err != nil {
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

	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"console.example.net", "console.example.org"}

	kernelCfg, err := protoKernel.ConfigFromBytes(dc.BootstrapYAMLs[0])
	if err != nil {
		t.Fatalf("parsing kernel bootstrap YAML: %v", err)
	}
	if got := kernelCfg.GetConfigs().GetGatewayConfig().GetExternalHostnames(); !slices.Equal(got, want) {
		t.Errorf("gateway external_hostnames = %v, want %v", got, want)
	}
	if got := kernelCfg.GetIssuer(); got != "https://console.example.net" {
		t.Errorf("kernel issuer = %q, want https://console.example.net", got)
	}
}

func TestKernelBootstrapCarriesGatewayExternalTLS(t *testing.T) {
	dir := t.TempDir()
	cfg := &protoOperator.Config{
		Namespace:    "schematic",
		Fqdn:         "schematic.localtest.me",
		SpiffePrefix: "local.dev",
		Topology: &protoOperator.Topology{
			KernelNodes:   1,
			GatewayNodes:  1,
			EventbusNodes: 1,
		},
	}
	if err := GenerateCrypto(cfg, 1, 0, cfg.Fqdn, cfg.SpiffePrefix); err != nil {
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
	if err := os.WriteFile(filepath.Join(servicesDir, "gateway.yaml"), []byte("{}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Parse the first kernel bootstrap YAML back to proto and verify the
	// gateway config inside kernel's services holder carries TLS fields.
	if len(dc.BootstrapYAMLs) == 0 {
		t.Fatal("no kernel bootstrap YAMLs generated")
	}
	kernelCfg, err := protoKernel.ConfigFromBytes(dc.BootstrapYAMLs[0])
	if err != nil {
		t.Fatalf("parsing kernel bootstrap YAML: %v", err)
	}
	if kernelCfg.Configs == nil {
		t.Fatal("kernel config has no services holder (Configs is nil)")
	}
	gwInKernel := kernelCfg.Configs.GatewayConfig
	if gwInKernel == nil {
		t.Fatal("kernel config has no GatewayConfig in services holder")
	}
	if gwInKernel.ExternalTlsMode != protoGateway.ExternalTlsMode_EXTERNAL_TLS_MODE_CERT_CHAIN {
		t.Fatalf("kernel gateway config external_tls_mode = %v, want CERT_CHAIN", gwInKernel.ExternalTlsMode)
	}
	if len(gwInKernel.ExternalHostnames) == 0 || gwInKernel.ExternalHostnames[0] != "schematic.localtest.me" {
		t.Fatalf("kernel gateway config external_hostnames = %v, want [schematic.localtest.me]", gwInKernel.ExternalHostnames)
	}
	if gwInKernel.ExternalCertPem == "" {
		t.Fatal("kernel gateway config external_cert_pem is empty")
	}
	if !strings.Contains(gwInKernel.ExternalCertPem, "BEGIN CERTIFICATE") {
		t.Fatalf("kernel gateway config external_cert_pem not PEM:\n%s", gwInKernel.ExternalCertPem)
	}
	if gwInKernel.ExternalKeyPem == "" {
		t.Fatal("kernel gateway config external_key_pem is empty")
	}
	if !strings.Contains(gwInKernel.ExternalKeyPem, "PRIVATE KEY") {
		t.Fatalf("kernel gateway config external_key_pem not PEM:\n%s", gwInKernel.ExternalKeyPem)
	}
	if len(gwInKernel.RootCa) == 0 {
		t.Fatal("kernel gateway config root_ca is empty")
	}
	// The edge forwards no port 80, so a listener bound here would only be a
	// second plaintext surface.
	if gwInKernel.GetHttpListener() != nil {
		t.Errorf("gateway config set an http_listener: %v", gwInKernel.GetHttpListener())
	}

	// The chain and key are exactly the edge material the operator holds, in
	// both deliveries: kernel's services holder and the gateway's own config.
	persisted, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, err := GatewayExternalTLSPEM(persisted)
	if err != nil {
		t.Fatal(err)
	}
	if gwInKernel.ExternalCertPem != certPEM || gwInKernel.ExternalKeyPem != keyPEM {
		t.Error("kernel gateway config does not carry the operator's edge chain and key")
	}
	var gwSvc struct {
		ExternalTlsMode string `yaml:"external_tls_mode"`
		ExternalCertPem string `yaml:"external_cert_pem"`
		ExternalKeyPem  string `yaml:"external_key_pem"`
	}
	if err := yaml.Unmarshal(dc.PodConfigs["gateway0"], &gwSvc); err != nil {
		t.Fatalf("parsing gateway config: %v", err)
	}
	if gwSvc.ExternalTlsMode != "EXTERNAL_TLS_MODE_CERT_CHAIN" {
		t.Errorf("gateway config external_tls_mode = %q, want EXTERNAL_TLS_MODE_CERT_CHAIN", gwSvc.ExternalTlsMode)
	}
	if gwSvc.ExternalCertPem != certPEM || gwSvc.ExternalKeyPem != keyPEM {
		t.Error("gateway config does not carry the operator's edge chain and key")
	}
}

// TestGenerateRendersNoLetsencrypt: the letsencrypt service retired with the
// in-deployment ACME path (tacplus-dev/roadmap
// decisions/certificates-by-pipeline-2026-11-03.md). Nothing the operator
// emits for a deployment names it: no bundle or values entry, no config file,
// no kernel delegate, no holder entry, no kernel-authenticated service.
func TestGenerateRendersNoLetsencrypt(t *testing.T) {
	dir := t.TempDir()
	cfg := &protoOperator.Config{
		Namespace:    "cavalier",
		Fqdn:         "console.example.net",
		SpiffePrefix: "local.dev",
		Topology: &protoOperator.Topology{
			KernelNodes:   1,
			GatewayNodes:  1,
			EventbusNodes: 1,
		},
	}
	if err := GenerateCrypto(cfg, 1, 0, cfg.Fqdn, cfg.SpiffePrefix); err != nil {
		t.Fatal(err)
	}
	if err := SaveSettings(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := SaveCrypto(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "services", "kernel.yaml"), []byte("{}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureServiceDelegates(dir, cfg); err != nil {
		t.Fatal(err)
	}

	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, y := range dc.BootstrapYAMLs {
		if strings.Contains(strings.ToLower(string(y)), "letsencrypt") {
			t.Errorf("kernel bootstrap %d names letsencrypt:\n%s", i, y)
		}
	}
	vals, err := yaml.Marshal(ServiceConfigValues(dc))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(vals)), "letsencrypt") {
		t.Errorf("chart values name letsencrypt:\n%s", vals)
	}
	b, err := BuildBundle(dir)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := yaml.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(bundle)), "letsencrypt") {
		t.Errorf("config bundle names letsencrypt:\n%s", bundle)
	}
	if slices.Contains(DeployedKernelAuthServices(dc.Cfg), "letsencrypt") {
		t.Errorf("letsencrypt is a deployed kernel-authenticated service: %v", DeployedKernelAuthServices(dc.Cfg))
	}
}

// TestBuildConfigOutputWritesAppServiceConfigsAndPrunesRetiredOnes covers the
// on-disk config path, which had drifted from the in-memory one.
//
// `apply` builds its bundle in memory (BundleFromConfigs), and that path always
// included AppConfigs — so app services worked and nothing pointed at the gap.
// `build` writes configs to disk and packs whatever it finds, and that path had
// no AppConfigs loop at all: the portable bundle carried no config for any
// application service, and a service started from it comes up with an empty
// config, which is a crash and not a degraded mode.
//
// The same function only ever wrote files, never removed them, so a service
// dropped from the topology kept being packed with its last config forever.
func TestBuildConfigOutputWritesAppServiceConfigsAndPrunesRetiredOnes(t *testing.T) {
	dir := t.TempDir()
	cfg := &protoOperator.Config{
		Namespace:    "schematic",
		Fqdn:         "console.example.com",
		SpiffePrefix: "local.dev",
		Topology: &protoOperator.Topology{
			KernelNodes:   1,
			GatewayNodes:  1,
			EventbusNodes: 1,
			AppServices:   map[string]int32{"echo": 1},
		},
	}
	if err := GenerateCrypto(cfg, 1, 0, cfg.Fqdn, cfg.SpiffePrefix); err != nil {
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

	// A config left behind by a service that is no longer in the topology.
	// anthropic-proxy was retired with the rest of proto-app and its config was
	// still being packed into bundles weeks later.
	configsDir := filepath.Join(dir, "configs")
	if err := os.MkdirAll(configsDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configsDir, "anthropic.yaml"), []byte("stale: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A non-YAML file a human kept here must survive.
	if err := os.WriteFile(filepath.Join(configsDir, "bootstrap0.yaml.bak"), []byte("keep me\n"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := BuildConfigOutput(dir); err != nil {
		t.Fatal(err)
	}

	echoCfg, err := os.ReadFile(filepath.Join(configsDir, "echo0.yaml"))
	if err != nil {
		t.Fatalf("app service echo has no config on disk: %v", err)
	}
	if len(echoCfg) == 0 {
		t.Fatal("echo0.yaml is empty — an empty config is a startup crash, not a default")
	}

	if _, err := os.Stat(filepath.Join(configsDir, "anthropic.yaml")); !os.IsNotExist(err) {
		t.Errorf("config for a retired service was not pruned (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(configsDir, "bootstrap0.yaml.bak")); err != nil {
		t.Errorf("a non-YAML file was removed: %v", err)
	}
	// Guard: pruning must not eat the live topology's own configs.
	for _, want := range []string{"ca.pem", "bootstrap0.yaml", "gateway0.yaml", "eventbus0.yaml"} {
		if _, err := os.Stat(filepath.Join(configsDir, want)); err != nil {
			t.Errorf("pruning removed a live config %s: %v", want, err)
		}
	}
}

// TestServiceConfigProviderCachesPki simulates two reconciles: the provider
// closure must reuse the cached PKI rather than minting fresh material on
// every call. Fresh material each reconcile changes the chart's config
// checksum and rolls the pods every interval.
func TestServiceConfigProviderCachesPki(t *testing.T) {
	dir := t.TempDir()
	cfg := &protoOperator.Config{
		Namespace:    "schematic",
		Fqdn:         "console.example.com",
		SpiffePrefix: "local.dev",
		Topology: &protoOperator.Topology{
			KernelNodes: 1,
		},
	}
	if err := GenerateCrypto(cfg, 1, 0, cfg.Fqdn, cfg.SpiffePrefix); err != nil {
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

	provider := NewServiceConfigProvider(dir, nil)

	serviceConfig := func(svc string, sc *reconciler.ServiceConfigs) string {
		entry, ok := sc.Values[svc].(map[string]interface{})
		if !ok {
			t.Fatalf("service configs missing %s: %#v", svc, sc.Values)
		}
		yaml, ok := entry["config"].(string)
		if !ok || yaml == "" {
			t.Fatalf("service configs %s has empty config: %#v", svc, entry)
		}
		return yaml
	}

	first, err := provider(0)
	if err != nil {
		t.Fatal(err)
	}
	second, err := provider(0)
	if err != nil {
		t.Fatal(err)
	}

	// The PKI-derived kernel bootstrap must be stable.
	if got, want := serviceConfig("kernel0", second), serviceConfig("kernel0", first); got != want {
		t.Fatal("kernel0 config changed between reconciles")
	}
}

// TestBuildKernelConfigRendersTraceRoles pins kernel.yaml's trace_roles into
// the kernel Config the operator emits (tacplus-dev/tacplus#1169): the loader
// had no field for it, so a fleet's trace_roles (seatrials' requester_may_watch)
// never reached kernel; unset, kernel keeps its own default.
func TestBuildKernelConfigRendersTraceRoles(t *testing.T) {
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(servicesDir, 0755); err != nil {
		t.Fatal(err)
	}
	kernelYAML := []byte(`trace_roles:
  tenant_services: [skipper]
  platform_services: [admiral]
  requester_may_watch: true
`)
	if err := os.WriteFile(filepath.Join(servicesDir, "kernel.yaml"), kernelYAML, 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := BuildKernelConfigProto(dir)
	if err != nil {
		t.Fatal(err)
	}
	tr := cfg.GetTraceRoles()
	if tr == nil || !tr.GetRequesterMayWatch() ||
		len(tr.GetTenantServices()) != 1 || tr.GetTenantServices()[0] != "skipper" ||
		len(tr.GetPlatformServices()) != 1 || tr.GetPlatformServices()[0] != "admiral" {
		t.Fatalf("trace_roles = %v, want tenant [skipper], platform [admiral], requester_may_watch", tr)
	}

	if err := os.WriteFile(filepath.Join(servicesDir, "kernel.yaml"), []byte("delegates: []\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err = BuildKernelConfigProto(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GetTraceRoles() != nil {
		t.Fatalf("trace_roles = %v, want unset (kernel's default)", cfg.GetTraceRoles())
	}
}
