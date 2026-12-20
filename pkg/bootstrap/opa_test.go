package bootstrap

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/tacplus-dev/operator/tacplus/grants"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	protoFilesystem "github.com/tacplus-dev/operator/tacplus/types/sys/filesystem"
)

func TestLoadOPAPolicyIsStable(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.rego"), []byte("package entitlements\n"), 0644); err != nil {
		t.Fatal(err)
	}

	first, err := LoadOPAPolicy(dir, "data.entitlements.eval")
	if err != nil {
		t.Fatal(err)
	}
	second, err := LoadOPAPolicy(dir, "data.entitlements.eval")
	if err != nil {
		t.Fatal(err)
	}

	if first.GetCreated() != stablePolicyCreated {
		t.Fatalf("created = %d, want %d", first.GetCreated(), stablePolicyCreated)
	}
	if first.GetCreated() < 1735689600 {
		t.Fatalf("created = %d, want at least 1735689600", first.GetCreated())
	}
	if !proto.Equal(first, second) {
		t.Fatalf("loading the same OPA policy twice produced different protos:\nfirst=%v\nsecond=%v", first, second)
	}
}

func TestLoadOptionalOPAPolicy(t *testing.T) {
	missing, err := LoadOptionalOPAPolicy(filepath.Join(t.TempDir(), "missing"), "data.proxypolicy.eval")
	if err != nil {
		t.Fatal(err)
	}
	if missing != nil {
		t.Fatalf("missing optional policy = %v, want nil", missing)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.rego"), []byte("package proxypolicy\n"), 0644); err != nil {
		t.Fatal(err)
	}
	policy, err := LoadOptionalOPAPolicy(dir, "data.proxypolicy.eval")
	if err != nil {
		t.Fatal(err)
	}
	if policy == nil {
		t.Fatal("policy = nil, want loaded policy")
	}
	if got, want := policy.GetEntryPoint(), "data.proxypolicy.eval"; got != want {
		t.Fatalf("entry_point = %q, want %q", got, want)
	}
}

// This test used to require ANTHROPIC_ANY in defaultMainRego. anthropic left the
// platform, the generator's own comment says so, and the rego stopped naming it
// -- so the assertion had been failing, pinning a symbol the catalog does not
// know and that expands to nothing. Assert what the rego must actually satisfy:
// every grant it hands out is a real, non-empty package wildcard.
func TestDefaultOPAPolicyUsesGeneratedGrantNames(t *testing.T) {
	if strings.Contains(defaultMainRego, "_RPCS_ANY") {
		t.Fatalf("defaultMainRego contains legacy *_RPCS_ANY grants")
	}
	tokens := regexp.MustCompile(`"([A-Z0-9_]+_ANY)"`).FindAllStringSubmatch(defaultMainRego, -1)
	if len(tokens) == 0 {
		t.Fatal("defaultMainRego grants no wildcards at all")
	}
	for _, m := range tokens {
		token := m[1]
		g, ok := grants.Lookup(token)
		if !ok {
			t.Errorf("defaultMainRego grants %q, which is not in the generated catalog", token)
			continue
		}
		if g.Capability != "ANY" {
			t.Errorf("defaultMainRego grants %q, which is not a package wildcard", token)
		}
		if len(grants.Expand(token)) == 0 {
			t.Errorf("defaultMainRego grants %q, which expands to no RPCs", token)
		}
	}
}

// The generated IDP policy must be fail-CLOSED on a missing groups claim.
// It used to carry a `roles := {"admin"} if { trusted_issuer; not
// input.claims.groups }` rule, so a token from any trusted issuer that simply
// omitted the claim was handed the admin role -- and with it KERNEL_ANY, the
// cluster's administrative surface and its own token-minting authority. Assert
// the general shape rather than the one deleted rule: `default roles := set()`
// is the only answer for a token that asserts nothing, and every rule that
// produces roles must read the groups claim to do it.
func TestDefaultIdpPolicyFailsClosedWithoutGroupsClaim(t *testing.T) {
	bundle := DefaultOPABundle([]string{"https://idp.example.com"}, nil, false)
	var claims string
	for _, sub := range bundle.GetDirectories() {
		if sub.GetName() != "idp" {
			continue
		}
		for _, f := range sub.GetFiles() {
			if f.GetName() == "claims.rego" {
				claims = string(f.GetContent())
			}
		}
	}
	if claims == "" {
		t.Fatal("generated bundle has no idp/claims.rego")
	}

	if !strings.Contains(claims, "default roles := set()") {
		t.Error("idp/claims.rego does not default roles to the empty set")
	}

	// Split on the rule heads so each `roles := ...` body can be inspected on
	// its own. The head is line-anchored, which is what keeps the `user_roles`
	// comprehension inside a body -- and the indented `default roles` line --
	// from reading as rules of their own. The first chunk is the preamble.
	chunks := strings.Split(claims, "\nroles := ")
	rules := 0
	for _, chunk := range chunks[1:] {
		body, _, ok := strings.Cut(chunk, "\n}")
		if !ok {
			t.Fatalf("unterminated roles rule in idp/claims.rego:\n%s", chunk)
		}
		rules++
		if !strings.Contains(body, "input.claims.groups") {
			t.Errorf("a roles rule grants roles without reading the groups claim:\nroles := %s\n}", body)
		}
		if strings.Contains(body, "not input.claims.groups") {
			t.Errorf("a roles rule grants roles BECAUSE the groups claim is absent:\nroles := %s\n}", body)
		}
	}
	if rules == 0 {
		t.Error("idp/claims.rego has no roles rule at all")
	}
}

// The generated policy must be able to name a tenant for a configured IDP.
// Kernel refuses to mint a user token whose namespace the policy did not
// supply, so without this rule every login in an operator-bootstrapped cluster
// fails; before the fail-closed kernel change, the same silence minted every
// IdP user at the cluster ROOT instead. Both halves have to hold together.
func TestTenantNamespaceRuleForConfiguredIdp(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "operator.yaml"), "tenants:\n  - acme\n  - beta\n")
	writeTestFile(t, filepath.Join(dir, "tenants", "acme", "oauth.yaml"),
		"providers:\n"+
			"  - enable: true\n"+
			"    issuer_url: https://idp.acme.example\n"+
			"    client_id: acme-web\n"+
			"    client_secret: s\n")
	// beta shares nothing with acme, and carries a disabled provider that must
	// not reach the policy.
	writeTestFile(t, filepath.Join(dir, "tenants", "beta", "oauth.yaml"),
		"providers:\n"+
			"  - enable: true\n"+
			"    issuer_url: https://idp.beta.example\n"+
			"    client_id: beta-web\n"+
			"    client_secret: s\n"+
			"  - enable: false\n"+
			"    issuer_url: https://old.beta.example\n"+
			"    client_id: retired\n"+
			"    client_secret: s\n")

	idps, err := LoadTenantIdps(dir)
	if err != nil {
		t.Fatalf("LoadTenantIdps: %v", err)
	}
	want := []TenantIdp{
		{IssuerURL: "https://idp.acme.example", ClientID: "acme-web", TenantNamespace: "/tenants/acme"},
		{IssuerURL: "https://idp.beta.example", ClientID: "beta-web", TenantNamespace: "/tenants/beta"},
	}
	if !reflect.DeepEqual(idps, want) {
		t.Fatalf("LoadTenantIdps = %+v, want %+v", idps, want)
	}

	rego := bundleFile(t, DefaultOPABundle(nil, idps, false), "tenants", "namespace.rego")

	if !strings.Contains(rego, `default namespace := ""`) {
		t.Error("tenants/namespace.rego does not default the namespace to empty")
	}
	if strings.Contains(rego, `namespace := "/"`) {
		t.Error("tenants/namespace.rego falls back to the cluster root")
	}
	for _, want := range []string{
		"namespace := \"/tenants/acme\" if {\n\tinput.claims.origin_iss == \"https://idp.acme.example\"\n\taud_matches(\"acme-web\")\n}",
		"namespace := \"/tenants/beta\" if {\n\tinput.claims.origin_iss == \"https://idp.beta.example\"\n\taud_matches(\"beta-web\")\n}",
	} {
		if !strings.Contains(rego, want) {
			t.Errorf("tenants/namespace.rego is missing rule:\n%s\n\ngot:\n%s", want, rego)
		}
	}
	if strings.Contains(rego, "retired") {
		t.Error("a disabled provider reached the generated policy")
	}

	// The eval rules must actually read it, or the rule above is dead weight.
	main := bundleFile(t, DefaultOPABundle(nil, idps, false), "", "main.rego")
	if !strings.Contains(main, "import data.entitlements.tenants") ||
		!strings.Contains(main, `"namespace": tenants.namespace`) {
		t.Errorf("main.rego does not put the tenant namespace in the eval result:\n%s", main)
	}
}

// An issuer shared by two tenants gets exact (issuer, client_id) rules only.
// The audience-less issuer shortcut would otherwise have to pick one of them.
func TestSharedIssuerGetsNoIssuerOnlyRule(t *testing.T) {
	rego := bundleFile(t, DefaultOPABundle(nil, []TenantIdp{
		{IssuerURL: "https://shared.example", ClientID: "a", TenantNamespace: "/tenants/acme"},
		{IssuerURL: "https://shared.example", ClientID: "b", TenantNamespace: "/tenants/beta"},
		{IssuerURL: "https://solo.example", ClientID: "c", TenantNamespace: "/tenants/acme"},
	}, false), "tenants", "namespace.rego")

	if strings.Contains(rego, "namespace := \"/tenants/acme\" if {\n\tinput.claims.origin_iss == \"https://shared.example\"\n}") ||
		strings.Contains(rego, "namespace := \"/tenants/beta\" if {\n\tinput.claims.origin_iss == \"https://shared.example\"\n}") {
		t.Errorf("an issuer serving two tenants got an issuer-only rule:\n%s", rego)
	}
	if !strings.Contains(rego, "namespace := \"/tenants/acme\" if {\n\tinput.claims.origin_iss == \"https://solo.example\"\n}") {
		t.Errorf("an issuer serving one tenant got no issuer-only rule:\n%s", rego)
	}
}

// Two tenants claiming the same (issuer, client_id) would render a policy OPA
// rejects at eval time ("complete rules must not produce multiple outputs").
func TestDuplicateIdpKeyAcrossTenantsIsRejected(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "operator.yaml"), "tenants:\n  - acme\n  - beta\n")
	body := "providers:\n  - enable: true\n    issuer_url: https://idp.example\n    client_id: shared\n    client_secret: s\n"
	writeTestFile(t, filepath.Join(dir, "tenants", "acme", "oauth.yaml"), body)
	writeTestFile(t, filepath.Join(dir, "tenants", "beta", "oauth.yaml"), body)

	if _, err := LoadTenantIdps(dir); err == nil {
		t.Fatal("two tenants claiming one IDP key was accepted")
	}
}

// generate renders namespace.rego from tenants/*/oauth.yaml when services/opa
// does not exist; a claim-matchers-only tenant must get its (issuer, claim)
// rule there too, and its shared issuer costs a provider tenant on the same
// issuer its issuer-only rule.
func TestTenantNamespaceRuleForClaimMatcher(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "operator.yaml"), "tenants:\n  - acme\n  - beta\n")
	writeTestFile(t, filepath.Join(dir, "tenants", "acme", "oauth.yaml"),
		"providers: []\n"+
			"claim_matchers:\n"+
			"  - provider_issuer_url: https://accounts.google.com\n"+
			"    claim_key: hd\n"+
			"    claim_value: acme.com\n")
	writeTestFile(t, filepath.Join(dir, "tenants", "beta", "oauth.yaml"),
		"providers:\n"+
			"  - enable: true\n"+
			"    issuer_url: https://accounts.google.com\n"+
			"    client_id: beta-web\n"+
			"    client_secret: s\n")

	idps, err := LoadTenantIdps(dir)
	if err != nil {
		t.Fatalf("LoadTenantIdps: %v", err)
	}
	want := []TenantIdp{
		{IssuerURL: "https://accounts.google.com", ClaimKey: "hd", ClaimValue: "acme.com", TenantNamespace: "/tenants/acme"},
		{IssuerURL: "https://accounts.google.com", ClientID: "beta-web", TenantNamespace: "/tenants/beta"},
	}
	if !reflect.DeepEqual(idps, want) {
		t.Fatalf("LoadTenantIdps = %+v, want %+v", idps, want)
	}

	rego := bundleFile(t, DefaultOPABundle(nil, idps, false), "tenants", "namespace.rego")
	for _, want := range []string{
		"namespace := \"/tenants/acme\" if {\n\tinput.claims.provider_iss == \"https://accounts.google.com\"\n\tinput.claims[\"hd\"] == \"acme.com\"\n}",
		"namespace := \"/tenants/beta\" if {\n\tinput.claims.origin_iss == \"https://accounts.google.com\"\n\taud_matches(\"beta-web\")\n}",
	} {
		if !strings.Contains(rego, want) {
			t.Errorf("tenants/namespace.rego is missing rule:\n%s\n\ngot:\n%s", want, rego)
		}
	}
	if strings.Contains(rego, "\tinput.claims.origin_iss == \"https://accounts.google.com\"\n}") {
		t.Errorf("an issuer shared with a claim matcher got an issuer-only rule:\n%s", rego)
	}
}

// Two tenants claiming the same (issuer, claim, value) would render a policy
// OPA rejects at eval time, as two tenants claiming one provider would.
func TestDuplicateClaimMatcherAcrossTenantsIsRejected(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "operator.yaml"), "tenants:\n  - acme\n  - beta\n")
	body := "claim_matchers:\n  - provider_issuer_url: https://accounts.google.com\n    claim_key: hd\n    claim_value: acme.com\n"
	writeTestFile(t, filepath.Join(dir, "tenants", "acme", "oauth.yaml"), body)
	writeTestFile(t, filepath.Join(dir, "tenants", "beta", "oauth.yaml"), body)

	if _, err := LoadTenantIdps(dir); err == nil {
		t.Fatal("two tenants claiming one claim matcher was accepted")
	}
}

// emailDomainMatcher is an oauth.yaml claiming one email_domain on issuer.
func emailDomainMatcher(issuer, domain string) string {
	return "claim_matchers:\n  - provider_issuer_url: " + issuer + "\n    claim_key: email_domain\n    claim_value: " + domain + "\n"
}

// An email_domain matcher anyone could satisfy, or one oauth's lowercased
// claim can never equal, is refused on load.
func TestUnsafeEmailDomainMatcherIsRejected(t *testing.T) {
	for _, tc := range []struct{ name, domain, wantErr string }{
		{"public mail domain", "gmail.com", "public mail domain"},
		{"apple relay domain", "privaterelay.appleid.com", "public mail domain"},
		{"uppercase", "Acme.com", "lowercase ASCII"},
		{"non-ASCII", "acmé.com", "lowercase ASCII"},
		{"empty", `""`, "lowercase ASCII"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "operator.yaml"), "tenants:\n  - acme\n")
			writeTestFile(t, filepath.Join(dir, "tenants", "acme", "oauth.yaml"),
				emailDomainMatcher("https://accounts.google.com", tc.domain))

			if _, err := LoadTenantIdps(dir); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadTenantIdps error = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

// A domain belongs to at most one tenant per issuer; the same domain on a
// different issuer is a different claim and is allowed.
func TestEmailDomainMatcherAcrossTenants(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "operator.yaml"), "tenants:\n  - acme\n  - beta\n")
	writeTestFile(t, filepath.Join(dir, "tenants", "acme", "oauth.yaml"),
		emailDomainMatcher("https://accounts.google.com", "acme.com"))
	writeTestFile(t, filepath.Join(dir, "tenants", "beta", "oauth.yaml"),
		emailDomainMatcher("https://accounts.google.com", "acme.com"))
	if _, err := LoadTenantIdps(dir); err == nil || !strings.Contains(err.Error(), "claimed by both") {
		t.Fatalf("LoadTenantIdps error = %v, want one containing %q", err, "claimed by both")
	}

	writeTestFile(t, filepath.Join(dir, "tenants", "beta", "oauth.yaml"),
		emailDomainMatcher("https://login.microsoftonline.com/common/v2.0", "acme.com"))
	idps, err := LoadTenantIdps(dir)
	if err != nil {
		t.Fatalf("LoadTenantIdps: %v", err)
	}
	if len(idps) != 2 {
		t.Fatalf("LoadTenantIdps = %+v, want both tenants' matchers", idps)
	}
}

// hd=X in one tenant and email_domain=X in another on the same issuer would
// match a Workspace user of X to both, so it is refused; one tenant may carry
// both.
func TestHdAndEmailDomainMatcherAcrossTenants(t *testing.T) {
	hd := "claim_matchers:\n  - provider_issuer_url: https://accounts.google.com\n    claim_key: hd\n    claim_value: acme.com\n"
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "operator.yaml"), "tenants:\n  - acme\n  - beta\n")
	writeTestFile(t, filepath.Join(dir, "tenants", "acme", "oauth.yaml"), hd)
	writeTestFile(t, filepath.Join(dir, "tenants", "beta", "oauth.yaml"),
		emailDomainMatcher("https://accounts.google.com", "acme.com"))
	if _, err := LoadTenantIdps(dir); err == nil || !strings.Contains(err.Error(), "claimed by both") {
		t.Fatalf("LoadTenantIdps error = %v, want one containing %q", err, "claimed by both")
	}

	writeTestFile(t, filepath.Join(dir, "operator.yaml"), "tenants:\n  - acme\n")
	writeTestFile(t, filepath.Join(dir, "tenants", "acme", "oauth.yaml"),
		hd+"  - provider_issuer_url: https://accounts.google.com\n    claim_key: email_domain\n    claim_value: acme.com\n")
	idps, err := LoadTenantIdps(dir)
	if err != nil {
		t.Fatalf("LoadTenantIdps: %v", err)
	}
	if len(idps) != 2 {
		t.Fatalf("LoadTenantIdps = %+v, want both of acme's matchers", idps)
	}
}

// A company email_domain matcher loads and renders its (issuer, claim) rule.
func TestTenantNamespaceRuleForEmailDomain(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "operator.yaml"), "tenants:\n  - acme\n")
	writeTestFile(t, filepath.Join(dir, "tenants", "acme", "oauth.yaml"),
		emailDomainMatcher("https://accounts.google.com", "acme.com"))

	idps, err := LoadTenantIdps(dir)
	if err != nil {
		t.Fatalf("LoadTenantIdps: %v", err)
	}
	want := []TenantIdp{
		{IssuerURL: "https://accounts.google.com", ClaimKey: "email_domain", ClaimValue: "acme.com", TenantNamespace: "/tenants/acme"},
	}
	if !reflect.DeepEqual(idps, want) {
		t.Fatalf("LoadTenantIdps = %+v, want %+v", idps, want)
	}

	rego := bundleFile(t, DefaultOPABundle(nil, idps, false), "tenants", "namespace.rego")
	rule := "namespace := \"/tenants/acme\" if {\n\tinput.claims.provider_iss == \"https://accounts.google.com\"\n\tinput.claims[\"email_domain\"] == \"acme.com\"\n}"
	if !strings.Contains(rego, rule) {
		t.Errorf("tenants/namespace.rego is missing rule:\n%s\n\ngot:\n%s", rule, rego)
	}
}

// TestDefaultPolicyMakesUnroutedPeopleAPerson: when the fleet declares a
// personal identity tenant type, a login from Apple, Google or a Microsoft
// directory that no tenant routes holds role "person" — kernel mints it a
// personal token, and without a role its entitlements are empty. A login a
// tenant routes, or one from any other issuer, does not; and with no such type
// declared, kernel mints no personal token and no login is a person.
func TestDefaultPolicyMakesUnroutedPeopleAPerson(t *testing.T) {
	if _, err := exec.LookPath("opa"); err != nil {
		t.Skip("opa not on PATH")
	}
	for _, declared := range []bool{true, false} {
		dir := t.TempDir()
		idps := []TenantIdp{{IssuerURL: "https://accounts.google.com", ClaimKey: "email_domain", ClaimValue: "thescottsweb.com", TenantNamespace: "/tenants/scottsweb"}}
		if err := WriteDefaultOPAPolicy(dir, []string{"https://keycloak.example/realms/acme"}, idps, declared); err != nil {
			t.Fatal(err)
		}
		person := []string{}
		if declared {
			person = []string{"person"}
		}

		for _, tc := range []struct {
			name   string
			claims map[string]any
			want   []string
		}{
			{"gmail", map[string]any{"origin_iss": "https://accounts.google.com", "provider_iss": "https://accounts.google.com", "email_domain": "gmail.com"}, person},
			{"apple", map[string]any{"origin_iss": "https://appleid.apple.com", "provider_iss": "https://appleid.apple.com"}, person},
			{"microsoft directory", map[string]any{"origin_iss": "https://login.microsoftonline.com/9188040d-6c67-4c5b-b112-36a304b66dad/v2.0", "provider_iss": "https://login.microsoftonline.com/common/v2.0"}, person},
			{"microsoft common is no token issuer", map[string]any{"origin_iss": "https://login.microsoftonline.com/common/v2.0"}, []string{}},
			{"routed into scottsweb", map[string]any{"origin_iss": "https://accounts.google.com", "provider_iss": "https://accounts.google.com", "email_domain": "thescottsweb.com"}, []string{}},
			{"keycloak", map[string]any{"origin_iss": "https://keycloak.example/realms/unknown"}, []string{}},
		} {
			got := opaEval(t, dir, map[string]any{"claims": tc.claims}, "data.entitlements.roles")
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("declared=%v %s: roles = %v, want %v", declared, tc.name, got, tc.want)
			}
		}
	}
}

// The role "person" is rendered only when the fleet declares a personal
// identity tenant type, on every path that writes the default grants: the
// bundle itself, init-opa, and the policy deploy builds when the config dir
// has no services/opa. Without one, kernel mints no personal token, and the
// policy grants nothing that rests on that refusal alone.
func TestPersonRoleRuleOnlyWithPersonalIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *protoOperator.Config
		want bool
	}{
		{"declared", personalFixtureConfig(), true},
		{"typed, none personal", typedFixtureConfig(), false},
		{"no types", deploymentFixtureConfig(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := declaresPersonalIdentity(tc.cfg); got != tc.want {
				t.Fatalf("declaresPersonalIdentity = %v, want %v", got, tc.want)
			}
			grants := bundleFile(t, DefaultOPABundle(nil, nil, declaresPersonalIdentity(tc.cfg)), "grants", "static.rego")
			if got := strings.Contains(grants, personRoleRule); got != tc.want {
				t.Errorf("bundle grants hold the person rule = %v, want %v:\n%s", got, tc.want, grants)
			}

			dir := writeDeploymentFixture(t, tc.cfg)
			// opa runs and the config dir has no services/opa: deploy builds the default policy.
			writeTestFile(t, filepath.Join(dir, "services", "opa.yaml"), "{}\n")
			kernel, err := BuildKernelConfigProto(dir)
			if err != nil {
				t.Fatal(err)
			}
			deployed := bundleFile(t, kernel.GetConfigs().GetOpaConfig().GetEntitlementsPolicy().GetBundle(), "grants", "static.rego")
			if got := strings.Contains(deployed, personRoleRule); got != tc.want || !strings.Contains(deployed, "package entitlements.grants") {
				t.Errorf("deployed grants hold the person rule = %v, want %v:\n%s", got, tc.want, deployed)
			}

			// A services/opa/grants/static.rego carried over with the person rule:
			// deploy refuses it unless the role is declared, and init-opa rewrites
			// it to what the declarations say.
			staticPath := filepath.Join(OPAPolicyDir(dir), "grants", "static.rego")
			writeTestFile(t, filepath.Join(OPAPolicyDir(dir), "main.rego"), "package entitlements\n")
			writeTestFile(t, staticPath, defaultGrantsRego+personRoleRule)
			if _, err := BuildKernelConfigProto(dir); (err == nil) != tc.want || (err != nil && !strings.Contains(err.Error(), "declares no personal_identity tenant type")) {
				t.Errorf("deploy with a carried-over person rule: err = %v, want refused = %v", err, !tc.want)
			}
			if err := InitOPA(dir); err != nil {
				t.Fatal(err)
			}
			written := fileText(t, staticPath)
			if got := strings.Contains(written, personRoleRule); got != tc.want {
				t.Errorf("init-opa grants hold the person rule = %v, want %v:\n%s", got, tc.want, written)
			}
			if _, err := BuildKernelConfigProto(dir); err != nil {
				t.Errorf("deploy after init-opa: %v", err)
			}
		})
	}
}

// TestDefaultPolicyRoutesEveryRoleToItsTenant: the fallback main.rego names
// the routed tenant for every caller, and only the grants depend on the role.
// It once returned the namespace for admin alone, so a non-admin a claim
// matcher routed got no namespace and kernel minted them into /tenants/people.
func TestDefaultPolicyRoutesEveryRoleToItsTenant(t *testing.T) {
	if _, err := exec.LookPath("opa"); err != nil {
		t.Skip("opa not on PATH")
	}
	dir := t.TempDir()
	idps := []TenantIdp{{IssuerURL: "https://accounts.google.com", ClaimKey: "email_domain", ClaimValue: "thescottsweb.com", TenantNamespace: "/tenants/alpha"}}
	if err := WriteDefaultOPAPolicy(dir, []string{"https://accounts.google.com"}, idps, true); err != nil {
		t.Fatal(err)
	}

	routed := map[string]any{"origin_iss": "https://accounts.google.com", "provider_iss": "https://accounts.google.com", "email_domain": "thescottsweb.com"}
	admin := map[string]any{"groups": []string{"admin"}}
	for k, v := range routed {
		admin[k] = v
	}
	for _, tc := range []struct {
		name   string
		claims map[string]any
		want   string
	}{
		{"routed non-admin", routed, `{"namespace":"/tenants/alpha","token_entitlements":{}}`},
		{"routed admin", admin, `{"namespace":"/tenants/alpha","token_entitlements":{"grants":["KERNEL_ANY"]}}`},
		{"unmatched", map[string]any{"origin_iss": "https://keycloak.example/realms/unknown"}, `{"namespace":"","token_entitlements":{}}`},
	} {
		var got any
		opaEvalInto(t, dir, map[string]any{"claims": tc.claims}, "data.entitlements.eval", &got)
		var want any
		if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: eval = %v, want %v", tc.name, got, want)
		}
	}
}

// opaEval evaluates query against the policy in dir with input, and returns
// the value decoded into a []string.
func opaEval(t *testing.T, dir string, input map[string]any, query string) []string {
	t.Helper()
	var value []string
	opaEvalInto(t, dir, input, query, &value)
	return value
}

// opaEvalInto evaluates query against the policy in dir with input, and
// decodes the value into value.
func opaEvalInto(t *testing.T, dir string, input map[string]any, query string, value any) {
	t.Helper()
	inputPath := filepath.Join(t.TempDir(), "input.json")
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, inputPath, string(data))
	out, err := exec.Command("opa", "eval", "-f", "json", "-d", dir, "-i", inputPath, query).Output()
	if err != nil {
		t.Fatalf("opa eval %s: %v\n%s", query, err, out)
	}
	var result struct {
		Result []struct {
			Expressions []struct {
				Value json.RawMessage `json:"value"`
			} `json:"expressions"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("decoding opa output %s: %v", out, err)
	}
	if len(result.Result) != 1 || len(result.Result[0].Expressions) != 1 {
		t.Fatalf("opa eval %s: no single result in %s", query, out)
	}
	if err := json.Unmarshal(result.Result[0].Expressions[0].Value, value); err != nil {
		t.Fatalf("decoding opa value %s: %v", result.Result[0].Expressions[0].Value, err)
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// bundleFile returns the content of subdir/name in the bundle ("" subdir = root).
func bundleFile(t *testing.T, bundle *protoFilesystem.Directory, subdir, name string) string {
	t.Helper()
	files := bundle.GetFiles()
	if subdir != "" {
		files = nil
		for _, d := range bundle.GetDirectories() {
			if d.GetName() == subdir {
				files = d.GetFiles()
			}
		}
	}
	for _, f := range files {
		if f.GetName() == name {
			return string(f.GetContent())
		}
	}
	t.Fatalf("generated bundle has no %s/%s", subdir, name)
	return ""
}
