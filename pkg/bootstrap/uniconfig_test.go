// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	"github.com/tacplus-dev/operator/pkg/helm"
	protoOauth "github.com/tacplus-dev/operator/tacplus/types/services/oauth"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
)

// testAppleKey stands for a Sign in with Apple key: a P-256 key in PKCS#8,
// base64, the shape of a real one, which clears the secrets' 128-bit entropy
// floor. It is generated when the tests run, so the source holds no
// secret-shaped literal (gitleaks' generic-api-key).
var testAppleKey = newTestAppleKey()

func newTestAppleKey() string {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

// testVersion is an immutable secret version of the deployment's project.
func testVersion(secret string, n int) string {
	return "projects/tac-dev/secrets/" + secret + "/versions/" + string(rune('0'+n))
}

// pinnedProjects are the images the fixture's deployment renders, each pinned
// by digest in its images.yaml.
var pinnedProjects = []string{"kernel", "gateway", "eventbus", "oauth", "opa", "stratum", "redo", "llmproxy", "blobstore", "mailbox", "echo", "coop"}

// uniConfigFixture is a config dir as a deployment commits it plus the secrets
// its versions hold: the kmaker fixture's operator.yaml and crypto.yaml, every
// image pinned, a service config, an OPA policy file and secret-versions.yaml.
func uniConfigFixture(t *testing.T) string {
	t.Helper()
	dir, cfg := kmakerRetiredFixture(t)
	cfg.GitlabRegistryToken = "glpat-registry"
	cfg.LlmCredential = "sk-shared"
	cfg.LlmCredentialServices = []string{"llmproxy"}
	cfg.Topology.AppServices = map[string]int32{"llmproxy": 1}
	if err := SaveSettings(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := SaveCrypto(dir, cfg); err != nil {
		t.Fatal(err)
	}
	images := "image_digests:\n"
	for _, p := range pinnedProjects {
		images += "  " + p + ": sha256:" + strings.Repeat("ab", 32) + "\n"
	}
	writeTestFile(t, filepath.Join(dir, "images.yaml"), images)
	writeTestFile(t, filepath.Join(dir, "services", "gateway.yaml"), "enable_http3: true\n")
	writeTestFile(t, filepath.Join(dir, "services", "llmproxy.yaml"), "tool_call_timeout_ms: 30000\n")
	writeTestFile(t, filepath.Join(dir, "services", "opa", "idp", "claims.rego"), "package idp\n\ndefault admin := false\n")
	writeTestFile(t, filepath.Join(dir, SecretVersionsFile), "crypto: "+testVersion("fleet-crypto", 3)+"\n")
	return dir
}

func mustUniConfigYAML(t *testing.T, uc *protoOperatorV1.UniConfig) []byte {
	t.Helper()
	data, err := protoOperatorV1.UniConfigToYAML(uc)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A config dir assembled into a uni-config, serialized, parsed and expanded
// again is the same deployment: the same operator Config, the same service
// configs and policy files. The secrets travel under secrets, never in the
// committed part, and secret_versions names each one.
func TestUniConfigRoundTripsAConfigDir(t *testing.T) {
	dir := uniConfigFixture(t)
	uc, err := AssembleUniConfig(dir)
	if err != nil {
		t.Fatalf("AssembleUniConfig: %v", err)
	}
	op, err := UniConfigOperator(uc)
	if err != nil {
		t.Fatal(err)
	}
	if op.GetPki() != nil || op.GetLlmCredential() != "" || op.GetGitlabRegistryToken() != "" {
		t.Errorf("the committed part carries secret material: pki %v, llm_credential %q, gitlab_registry_token %q", op.GetPki() != nil, op.GetLlmCredential(), op.GetGitlabRegistryToken())
	}
	crypto, err := protoOperator.ConfigFromBytes([]byte(uc.GetSecrets().GetCrypto()))
	if err != nil {
		t.Fatalf("secrets.crypto is not a crypto.yaml: %v", err)
	}
	if crypto.GetPki().GetRootCa() == nil || crypto.GetLlmCredential() != "sk-shared" || crypto.GetGitlabRegistryToken() != "glpat-registry" {
		t.Errorf("secrets.crypto does not hold the PKI, the LLM credential and the registry token")
	}
	if got := uc.GetSecretVersions()["crypto"]; got != testVersion("fleet-crypto", 3) {
		t.Errorf("secret_versions.crypto = %q, want secret-versions.yaml's", got)
	}

	parsed, err := ParseUniConfig(mustUniConfigYAML(t, uc))
	if err != nil {
		t.Fatalf("ParseUniConfig of an assembled uni-config: %v", err)
	}
	out := filepath.Join(t.TempDir(), "work")
	if err := ExpandUniConfig(parsed, out); err != nil {
		t.Fatalf("ExpandUniConfig: %v", err)
	}

	want, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig(out)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got, want) {
		t.Errorf("expanded operator Config differs\n got: %v\nwant: %v", got, want)
	}
	for _, rel := range []string{
		"services/gateway.yaml",
		"services/kernel.yaml",
		"services/opa/idp/claims.rego",
	} {
		if g, w := string(readBytes(t, filepath.Join(out, rel))), string(readBytes(t, filepath.Join(dir, rel))); g != w {
			t.Errorf("%s = %q, want %q", rel, g, w)
		}
	}
	for _, rel := range []string{OperatorCryptoFile, ServiceSecretsFile} {
		info, err := os.Stat(filepath.Join(out, rel))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is mode %v; secret material must be readable by its owner only", rel, info.Mode().Perm())
		}
	}
}

// The binary serialization parses like the YAML one.
func TestParseUniConfigAcceptsBinary(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	data, err := proto.Marshal(uc)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseUniConfig(data)
	if err != nil {
		t.Fatalf("ParseUniConfig(binary): %v", err)
	}
	if !proto.Equal(parsed, uc) {
		t.Error("the binary uni-config parsed to a different message")
	}
}

// editUniConfig assembles the fixture, applies edit to its YAML document as a
// generic tree, and returns the edited document.
func editUniConfig(t *testing.T, edit func(doc map[string]any)) []byte {
	t.Helper()
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(mustUniConfigYAML(t, uc), &doc); err != nil {
		t.Fatal(err)
	}
	// The operator part is operator.yaml's text: edited as a tree, then put
	// back as text.
	var op map[string]any
	if err := yaml.Unmarshal([]byte(uc.GetOperator()), &op); err != nil {
		t.Fatal(err)
	}
	doc["operator"] = op
	edit(doc)
	if op, ok := doc["operator"].(map[string]any); ok {
		text, err := yaml.Marshal(op)
		if err != nil {
			t.Fatal(err)
		}
		doc["operator"] = string(text)
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// child returns the map at path in doc, made if missing. A key is a field's
// proto name, and matches its JSON name too: the YAML may spell either.
func child(doc map[string]any, path ...string) map[string]any {
	for _, p := range path {
		if _, ok := doc[p]; !ok {
			if _, ok := doc[jsonName(p)]; ok {
				p = jsonName(p)
			}
		}
		next, ok := doc[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			doc[p] = next
		}
		doc = next
	}
	return doc
}

// An unknown or retired field is refused by its path, wherever it is: the
// pipeline's diff stage must catch a typo before apply, not have it vanish.
func TestParseUniConfigRefusesUnknownFields(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
		want string
	}{
		{"top level", func(d map[string]any) { d["servcies"] = map[string]any{} }, "servcies"},
		{"operator", func(d map[string]any) { child(d, "operator")["fqdnn"] = "x" }, "operator.fqdnn"},
		{"retired field", func(d map[string]any) { child(d, "operator", "topology")["kmaker_nodes"] = 1 }, "operator.topology.kmaker_nodes (retired)"},
		{"nested service field", func(d map[string]any) {
			child(d, "services")["gateway"] = "tcp_listener: {portt: 443}"
		}, "services.gateway.tcp_listener.portt"},
		{"retired JSON name", func(d map[string]any) {
			child(d, "operator", "topology")["kmakerNodes"] = 1
		}, "operator.topology.kmakerNodes (retired)"},
		{"retired service field", func(d map[string]any) {
			child(d, "services")["gateway"] = "acme_backend: {}"
		}, "services.gateway.acme_backend (retired)"},
		{"kernel source field", func(d map[string]any) {
			child(d, "services")["kernel"] = "delegates: [{nmae: gateway}]"
		}, "services.kernel.delegates[0].nmae"},
		{"secrets", func(d map[string]any) { child(d, "secrets")["apple_key"] = "x" }, "secrets.apple_key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseUniConfig(editUniConfig(t, tc.edit))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseUniConfig error = %v, want it to name %q", err, tc.want)
			}
		})
	}
}

func TestParseUniConfigRedactsUnknownSecretKeys(t *testing.T) {
	const pasted = "MIGHAgEAMBMGByqGSM49AgEG+/secret=="
	long := strings.Repeat("a", 65)
	data := []byte("secrets:\n  \"" + pasted + "\": x\n  " + long + ": x\n  bogus_field: x\n")
	_, err := ParseUniConfig(data)
	if err == nil {
		t.Fatal("accepted unknown keys under secrets")
	}
	msg := err.Error()
	if strings.Contains(msg, pasted) || strings.Contains(msg, long) {
		t.Fatal("error disclosed an unknown secret key")
	}
	if strings.Count(msg, "secrets.<unnamed key>") != 2 || !strings.Contains(msg, "secrets.bogus_field") {
		t.Fatalf("unexpected unknown fields: %v", err)
	}
}

func TestUniConfigAcceptsOperatorTenantsAndIDs(t *testing.T) {
	data := editUniConfig(t, func(d map[string]any) {
		op := child(d, "operator")
		op["tenants"] = []any{"alpha"}
		op["tenant_ids"] = map[string]any{"alpha": "12345678"}
	})
	uc, err := ParseUniConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	record, err := RecordUniConfig(uc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseUniConfigRecord(mustUniConfigYAML(t, record)); err != nil {
		t.Fatal(err)
	}
	op, err := UniConfigOperator(record)
	if err != nil || len(op.GetTenants()) != 1 || op.GetTenants()[0] != "alpha" || op.GetTenantIds()["alpha"] != "12345678" {
		t.Fatal("operator.tenants or operator.tenant_ids lost in record")
	}
}

// A deployment's uni-config holds nothing of any tenant's (decisions/
// deterministic-deployments-2026-11-02.md, addendum): a tenant-scoped key is
// refused as such, wherever the document comes from, and assemble refuses a
// config dir that carries a tenant's configuration.
func TestUniConfigRefusesTenantScopedKeys(t *testing.T) {
	for _, key := range tenantScopedFields {
		t.Run(key, func(t *testing.T) {
			data := editUniConfig(t, func(d map[string]any) {
				d[key] = map[string]any{"alpha": map[string]any{"claim_matchers": []any{}}}
			})
			for name, parse := range map[string]func([]byte) (*protoOperatorV1.UniConfig, error){
				"ParseUniConfig": ParseUniConfig, "ParseUniConfigRecord": ParseUniConfigRecord,
			} {
				_, err := parse(data)
				if err == nil || !strings.Contains(err.Error(), key+" is tenant-scoped") {
					t.Errorf("%s error = %v, want %s refused as tenant-scoped", name, err, key)
				}
			}
		})
	}

	dir := uniConfigFixture(t)
	writeTestFile(t, filepath.Join(dir, "tenants", "alpha", "oauth.yaml"), "claim_matchers: []\n")
	if _, err := AssembleUniConfig(dir); err == nil || !strings.Contains(err.Error(), filepath.Join("tenants", "alpha")) {
		t.Errorf("AssembleUniConfig of a dir with a tenant's config = %v, want it refused, naming tenants/", err)
	}
}

// A missing required secret or secret version is refused by name.
func TestParseUniConfigRejectsOAuthClientSecretsInCommittedFields(t *testing.T) {
	for name, edit := range map[string]func(map[string]any){
		"service": func(d map[string]any) {
			child(d, "services")["oauth"] = "providers:\n  - name: example\n    client_secret: private-value\n"
		},
		"operator": func(d map[string]any) {
			child(d, "operator", "cluster_oauth")["providers"] = []any{map[string]any{"client_secret": "private-value"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			data := editUniConfig(t, edit)
			for _, parse := range []func([]byte) (*protoOperatorV1.UniConfig, error){ParseUniConfig, ParseUniConfigRecord} {
				_, err := parse(data)
				if err == nil || !strings.Contains(err.Error(), "client_secret") {
					t.Fatalf("expected client_secret rejection, got %v", err)
				}
			}
		})
	}
}

func TestParseUniConfigNamesMissingSecrets(t *testing.T) {
	appleVersion := func(d map[string]any) {
		child(d, "secret_versions")["oauth_apple_signin_key_p8"] = testVersion("fleet-apple", 1)
	}
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
		want string
	}{
		{"no secrets", func(d map[string]any) { delete(d, "secrets") }, "secrets.crypto"},
		{"no crypto", func(d map[string]any) { delete(child(d, "secrets"), "crypto") }, "secrets.crypto"},
		{"no crypto version", func(d map[string]any) { delete(d, "secret_versions"); delete(d, "secretVersions") }, "secret_versions.crypto"},
		{"no root CA", func(d map[string]any) { child(d, "secrets")["crypto"] = "llm_credential: " + testAppleKey + "\n" }, "pki.root_ca"},
		{"apple without its version", func(d map[string]any) {
			child(d, "services")["oauth"] = "providers:\n  - name: apple\n    enable: true\n    apple:\n      team_id: TEAM\n      key_id: KEY\n"
		}, "secret_versions.oauth_apple_signin_key_p8"},
		{"apple without its key", func(d map[string]any) {
			child(d, "services")["oauth"] = "providers:\n  - name: apple\n    enable: true\n    apple:\n      team_id: TEAM\n      key_id: KEY\n"
			appleVersion(d)
		}, "secrets.oauth_apple_signin_key_p8"},
		{"gmail without its version", func(d map[string]any) {
			child(d, "services")["mailbox"] = "gmail:\n  mailbox: crew@example.com\n"
		}, "secret_versions.mailbox_gmail_service_account_json"},
		{"a value no version names", func(d map[string]any) {
			child(d, "secrets")["oauth_apple_signin_key_p8"] = testAppleKey
		}, "secrets.oauth_apple_signin_key_p8 has no version"},
		{"a mutable version", func(d map[string]any) {
			child(d, "secret_versions")["crypto"] = "projects/tac-dev/secrets/fleet-crypto/versions/latest"
		}, "secret_versions.crypto is not an immutable secret version"},
		{"a version of no secret", func(d map[string]any) {
			child(d, "secret_versions")["pki"] = testVersion("fleet-pki", 1)
		}, "secret_versions.pki names no field"},
		{"under 128 bits", func(d map[string]any) {
			appleVersion(d)
			child(d, "secrets")["oauth_apple_signin_key_p8"] = "short"
		}, "estimated entropy below 128 bits"},
		{"a placeholder", func(d map[string]any) {
			appleVersion(d)
			child(d, "secrets")["oauth_apple_signin_key_p8"] = "REDACTED"
		}, "oauth_apple_signin_key_p8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseUniConfig(editUniConfig(t, tc.edit))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseUniConfig error = %v, want it to name %q", err, tc.want)
			}
		})
	}
}

// A record is the document without its secrets' values: it parses as a
// record, an applied document does not, and the two share one digest. The
// digest changes with what the deployment is (an image, a secret version), and
// a record's YAML holds no secret.
func TestUniConfigRecordAndDigest(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	record, err := RecordUniConfig(uc)
	if err != nil {
		t.Fatal(err)
	}
	if record.GetSecrets() != nil || uc.GetSecrets() == nil {
		t.Fatal("RecordUniConfig kept the secrets, or dropped them from its input")
	}
	recordYAML := mustUniConfigYAML(t, record)
	if strings.Contains(string(recordYAML), "BEGIN") {
		t.Error("the record holds PKI material")
	}
	if _, err := ParseUniConfigRecord(recordYAML); err != nil {
		t.Errorf("ParseUniConfigRecord of a record: %v", err)
	}
	if err := ValidateUniConfigRecord(recordYAML); err != nil {
		t.Errorf("ValidateUniConfigRecord of a record: %v", err)
	}
	if _, err := ParseUniConfigRecord(mustUniConfigYAML(t, uc)); err == nil || !strings.Contains(err.Error(), "secrets.crypto") {
		t.Errorf("ParseUniConfigRecord of an applied document = %v, want it refused naming secrets.crypto", err)
	}
	if _, err := ParseUniConfig(recordYAML); err == nil {
		t.Error("ParseUniConfig applied a record, which has no secret values")
	}

	digest := func(uc *protoOperatorV1.UniConfig) string {
		t.Helper()
		d, err := UniConfigDigest(uc)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(d, "sha256:") || len(d) != len("sha256:")+64 {
			t.Fatalf("digest %q is not sha256:<hex>", d)
		}
		return d
	}
	base := digest(uc)
	if digest(record) != base {
		t.Error("a record and the document applied from it have different digests")
	}
	if digest(proto.Clone(uc).(*protoOperatorV1.UniConfig)) != base {
		t.Error("the same document has two digests")
	}
	image := proto.Clone(uc).(*protoOperatorV1.UniConfig)
	image.Operator = strings.Replace(image.Operator, strings.Repeat("ab", 32), strings.Repeat("cd", 32), 1)
	if image.Operator == uc.Operator {
		t.Fatal("the fixture's operator part pins no image")
	}
	if digest(image) == base {
		t.Error("a new kernel image left the digest unchanged")
	}
	version := proto.Clone(uc).(*protoOperatorV1.UniConfig)
	version.SecretVersions["crypto"] = testVersion("fleet-crypto", 4)
	if digest(version) == base {
		t.Error("a new crypto version left the digest unchanged")
	}
}

// The redacted view is the generated RedactUniConfig: secret values are
// REDACTED, versions stay named, and the view can never be applied.
func TestRedactedUniConfig(t *testing.T) {
	data := editUniConfig(t, func(d map[string]any) {
		child(d, "secrets")["oauth_apple_signin_key_p8"] = testAppleKey
		child(d, "secret_versions")["oauth_apple_signin_key_p8"] = testVersion("fleet-apple", 2)
	})
	uc, err := ParseUniConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	view, err := RedactedUniConfig(uc)
	if err != nil {
		t.Fatal(err)
	}
	record, err := RecordUniConfig(uc)
	if err != nil {
		t.Fatal(err)
	}
	for name, output := range map[string][]byte{"record": mustUniConfigYAML(t, record), "redacted": view} {
		for _, secret := range []string{testAppleKey, uc.GetSecrets().GetCrypto(), "BEGIN", "sk-shared", "glpat-registry"} {
			if bytes.Contains(output, []byte(secret)) {
				t.Errorf("%s contains secret material", name)
			}
		}
	}
	for _, want := range []string{"REDACTED", testVersion("fleet-crypto", 3), testVersion("fleet-apple", 2)} {
		if !strings.Contains(string(view), want) {
			t.Errorf("the redacted view does not show %q", want)
		}
	}
	again, err := RedactedUniConfig(uc)
	if err != nil || string(again) != string(view) {
		t.Error("the redacted view is not deterministic")
	}
	if _, err := ParseUniConfig(view); err == nil {
		t.Error("a redacted view parsed as a uni-config to apply")
	}
}

// Secret material in the committed part is refused: it belongs in
// secrets.crypto, a secret version's value.
func TestParseUniConfigRefusesSecretsInTheCommittedPart(t *testing.T) {
	for field, value := range map[string]any{
		"gitlab_registry_token": "glpat-x",
		"llm_credential":        "sk-x",
		"pki":                   map[string]any{},
	} {
		t.Run(field, func(t *testing.T) {
			_, err := ParseUniConfig(editUniConfig(t, func(d map[string]any) { child(d, "operator")[field] = value }))
			if err == nil || !strings.Contains(err.Error(), "operator."+field) {
				t.Fatalf("ParseUniConfig error = %v, want it to name operator.%s", err, field)
			}
		})
	}
}

// validate checks each service's config against that service's Config, as
// generate does: an unknown key names the service and the key.
func TestValidateUniConfigNamesAnUnknownServiceKey(t *testing.T) {
	data := editUniConfig(t, func(d map[string]any) { child(d, "services")["gateway"] = "enable_htp3: true\n" })
	err := ValidateUniConfig(data)
	if err == nil || !strings.Contains(err.Error(), "gateway") || !strings.Contains(err.Error(), "enable_htp3") {
		t.Fatalf("ValidateUniConfig error = %v, want it to name gateway and enable_htp3", err)
	}
	// The assembled fixture pins every image it configures, and the
	// generator's own init image (config-select, secrets-file) is pinned by
	// digest (helm.InitImage, #17 step 4), so the fixture validates.
	if err := ValidateUniConfig(editUniConfig(t, func(map[string]any) {})); err != nil {
		t.Fatalf("ValidateUniConfig of the assembled fixture = %v, want it valid", err)
	}
}

// Every image a uni-config deploys is pinned by digest: one left on a tag
// would resolve at deploy time, and the record would not say what ran.
func TestValidateUniConfigRefusesAnUnpinnedImage(t *testing.T) {
	data := editUniConfig(t, func(d map[string]any) {
		op := child(d, "operator")
		for _, k := range []string{"image_digests", "imageDigests"} {
			if digests, ok := op[k].(map[string]any); ok {
				delete(digests, "kernel")
			}
		}
	})
	err := ValidateUniConfig(data)
	if err == nil || !strings.Contains(err.Error(), "pinned by digest") || !strings.Contains(err.Error(), "kernel") {
		t.Fatalf("ValidateUniConfig error = %v, want kernel's image refused as not pinned by digest", err)
	}
}

func TestValidateUniConfigRefusesUnpinnedLocalImages(t *testing.T) {
	t.Setenv("SCHEMATIC_LOCAL_IMAGES", "localhost:5000")
	data := editUniConfig(t, func(d map[string]any) {
		op := child(d, "operator")

		for _, k := range []string{"image_digests", "imageDigests"} {
			if digests, ok := op[k].(map[string]any); ok {
				delete(digests, "kernel")
			}
		}
	})
	err := ValidateUniConfig(data)
	if err == nil || !strings.Contains(err.Error(), "pinned by digest") || !strings.Contains(err.Error(), "localhost:5000/schematic/kernel:local") {
		t.Fatalf("ValidateUniConfig error = %v, want local images refused without digests", err)
	}
}

// Check the images selected by Helm, including init containers. An unused
// helper's image must have no effect on a fully pinned workload.
func TestUniConfigRenderedImagePins(t *testing.T) {
	charts := &helm.Charts{Files: map[string][]byte{
		"Chart.yaml": []byte("apiVersion: v2\nname: pins\nversion: 0.1.0\n"),
		"templates/_helpers.tpl": []byte(`{{- define "unused" -}}
image: busybox:latest
{{- end }}`),
		"templates/deploy.yaml": []byte(`apiVersion: apps/v1
kind: Deployment
metadata: {name: test}
spec:
  template:
    spec:
      initContainers: [{name: init, image: {{ .Values.init | quote }}}]
      containers: [{name: service, image: {{ .Values.service | quote }}}]
`),
	}}
	pinned := "sample@sha256:" + strings.Repeat("ab", 32)
	for _, tc := range []struct {
		init, service string
		want          []string
	}{
		{pinned, pinned, nil},
		{"busybox:1.36", pinned, []string{"busybox:1.36"}},
		{pinned, "sample@sha256:short", []string{"sample@sha256:short"}},
	} {
		got, err := unpinnedImages(charts, "default", map[string]any{"init": tc.init, "service": tc.service})
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("unpinnedImages = %v, %v; want %v", got, err, tc.want)
		}
	}
}

// The uni-config is expanded into a directory of its own: one that already
// holds a deployment's files could mix two of them.
func TestExpandUniConfigRefusesANonEmptyDir(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "operator.yaml"), "fqdn: other.example\n")
	if err := ExpandUniConfig(uc, dir); err == nil {
		t.Fatal("ExpandUniConfig wrote into a directory that already holds a deployment")
	}
}

// The in-cluster operator restarts when its uni-config changes, and its
// working directory (an emptyDir) outlives the container: the next start
// replaces what the last one expanded there, its working state included, so
// nothing of the old document is left.
func TestExpandUniConfigReplacesItsOwnExpansion(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "work")
	if err := ExpandUniConfig(uc, dir); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "configs", "stale.yaml"), "left by the last run\n")
	next := proto.Clone(uc).(*protoOperatorV1.UniConfig)
	delete(next.Services, "gateway")
	if err := ExpandUniConfig(next, dir); err != nil {
		t.Fatalf("ExpandUniConfig over its own expansion: %v", err)
	}
	for _, rel := range []string{"configs/stale.yaml", "services/gateway.yaml"} {
		if _, err := os.Stat(filepath.Join(dir, rel)); !os.IsNotExist(err) {
			t.Errorf("%s outlived the new uni-config (stat: %v)", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "services", "llmproxy.yaml")); err != nil {
		t.Errorf("the new uni-config's services/llmproxy.yaml is missing: %v", err)
	}
}

func TestExpandUniConfigResumesInterruptedCleanup(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, stopAt := range []string{"leftover", uniConfigExpandedMarker} {
		t.Run(stopAt, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, uniConfigExpandedMarker)
			leftover := filepath.Join(dir, "leftover")
			writeTestFile(t, marker, "")
			writeTestFile(t, leftover, "stale")
			interrupt := errors.New("cleanup interrupted")
			err := removePreviousExpansion(dir, func(path string) error {
				if filepath.Base(path) == stopAt {
					return interrupt
				}
				return os.RemoveAll(path)
			})
			if !errors.Is(err, interrupt) {
				t.Fatalf("cleanup error = %v, want interruption", err)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("interrupted cleanup lost its marker: %v", err)
			}
			if stopAt == uniConfigExpandedMarker {
				if _, err := os.Stat(leftover); !os.IsNotExist(err) {
					t.Fatalf("leftover still present at marker removal: %v", err)
				}
			}
			if err := ExpandUniConfig(uc, dir); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(leftover); !os.IsNotExist(err) {
				t.Fatalf("leftover survived expansion: %v", err)
			}
		})
	}
}

// A changed uni-config Secret reaches the operator's mount, and the operator
// restarts to render from it: watchFile reports the change, and nothing else.
func TestWatchFileReportsAChange(t *testing.T) {
	p := filepath.Join(t.TempDir(), "uni-config")
	writeTestFile(t, p, "one")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changed := watchFile(ctx, p, []byte("one"), 10*time.Millisecond)

	select {
	case <-changed:
		t.Fatal("watchFile reported a change before the file changed")
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
		t.Fatal("watchFile reported a missing file as changed")
	case <-time.After(100 * time.Millisecond):
	}
	writeTestFile(t, p, "two")
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("watchFile did not report the change")
	}
}

// A refresh between loading the document and starting the watcher must restart.
func TestWatchFileDetectsChangeBeforeWatchStarts(t *testing.T) {
	p := filepath.Join(t.TempDir(), "uni-config")
	writeTestFile(t, p, "new")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changed := watchFile(ctx, p, []byte("loaded"), 10*time.Millisecond)
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("watchFile missed change after loading")
	}
}

// assemble takes the secrets from the job's environment: crypto.yaml's content
// from one variable, each named secrets field from another. An unset variable
// or a field Secrets does not declare is refused by name.
func TestAssembleSecretsFromEnv(t *testing.T) {
	dir := uniConfigFixture(t)
	crypto := string(readBytes(t, filepath.Join(dir, OperatorCryptoFile)))
	if err := os.Remove(filepath.Join(dir, OperatorCryptoFile)); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, SecretVersionsFile), "crypto: "+testVersion("fleet-crypto", 3)+"\noauth_apple_signin_key_p8: "+testVersion("fleet-apple", 1)+"\n")
	env := map[string]string{"FLEET_CRYPTO_YAML": crypto, "FLEET_APPLE_KEY_P8": testAppleKey}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }

	uc, err := AssembleUniConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := assembleSecretsFromEnv(uc, "FLEET_CRYPTO_YAML", []string{"oauth_apple_signin_key_p8=FLEET_APPLE_KEY_P8"}, lookup); err != nil {
		t.Fatalf("assembleSecretsFromEnv: %v", err)
	}
	if uc.GetSecrets().GetCrypto() != crypto || uc.GetSecrets().GetOauthAppleSigninKeyP8() != testAppleKey {
		t.Errorf("secrets are not FLEET_CRYPTO_YAML's and the Apple key")
	}
	if _, err := ParseUniConfig(mustUniConfigYAML(t, uc)); err != nil {
		t.Errorf("the assembled uni-config does not parse: %v", err)
	}

	for _, tc := range []struct {
		crypto string
		fields []string
		want   string
	}{
		{"UNSET_CRYPTO", nil, "UNSET_CRYPTO"},
		{"", []string{"oauth_apple_signin_key_p8=UNSET"}, "UNSET"},
		{"", []string{"apple_key=FLEET_APPLE_KEY_P8"}, "secrets.apple_key"},
		{"", []string{"oauth_apple_signin_key_p8"}, "<field>=<VARIABLE>"},
	} {
		err := assembleSecretsFromEnv(&protoOperatorV1.UniConfig{Operator: uc.GetOperator()}, tc.crypto, tc.fields, lookup)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("assembleSecretsFromEnv(%q, %v) error = %v, want it to name %q", tc.crypto, tc.fields, err, tc.want)
		}
	}
}

// --uni-config expands the document into the config directory every command
// then reads, and refuses a document that does not parse before any command
// runs.
func TestUniConfigFlagExpandsIntoTheConfigDir(t *testing.T) {
	prevDir, prevSource, prevLoaded := configDir, uniConfigSource, loadedUniConfig
	t.Cleanup(func() { configDir, uniConfigSource, loadedUniConfig = prevDir, prevSource, prevLoaded })

	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "uni-config")
	writeTestFile(t, src, string(mustUniConfigYAML(t, uc)))
	configDir, uniConfigSource = filepath.Join(t.TempDir(), "work"), src
	if err := expandUniConfigFlag(rootCmd, nil); err != nil {
		t.Fatalf("expandUniConfigFlag: %v", err)
	}
	cfg, err := LoadConfig(resolveConfigDir())
	if err != nil {
		t.Fatal(err)
	}
	op, err := UniConfigOperator(uc)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GetFqdn() != op.GetFqdn() || cfg.GetPki().GetRootCa() == nil {
		t.Errorf("the config dir does not hold the uni-config's deployment: %v", cfg)
	}

	writeTestFile(t, src, "operator: {}\nservcies: {}\n")
	configDir = filepath.Join(t.TempDir(), "work")
	if err := expandUniConfigFlag(rootCmd, nil); err == nil || !strings.Contains(err.Error(), "servcies") {
		t.Errorf("expandUniConfigFlag of a bad document = %v, want it to name servcies", err)
	}
}

// Run the actual command entry point in a fresh process so both standard
// streams (including Cobra diagnostics) and flag defaults match the CLI.
func TestUniConfigCLIProcess(t *testing.T) {
	if os.Getenv("OPERATOR_TEST_UNICONFIG_CLI") == "1" {
		rootCmd.SetArgs(os.Args[3:]) // test selector, "--", then operator arguments
		if err := Execute(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func runUniConfigCLI(t *testing.T, args ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestUniConfigCLIProcess$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "OPERATOR_TEST_UNICONFIG_CLI=1")
	return cmd.CombinedOutput()
}

func TestUniConfigTempDirRemovedWhenExecuteReturns(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "input.yaml")
	writeTestFile(t, src, string(mustUniConfigYAML(t, uc)))
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("SCHEMATIC_OPERATOR_DIR", t.TempDir())
	checkEmpty := func() {
		t.Helper()
		entries, err := os.ReadDir(tmp)
		if err != nil || len(entries) != 0 {
			t.Fatalf("temporary expansion survived Execute: %v, %v", entries, err)
		}
	}
	// Assemble can recover the deployment and its crypto only while the
	// expanded directory exists. After Execute returns, even its root is gone.
	out, err := runUniConfigCLI(t, "--uni-config", src, "uni-config", "assemble")
	if err != nil {
		t.Fatal(err)
	}
	roundTrip, err := ParseUniConfig(out)
	if err != nil || !proto.Equal(uc, roundTrip) {
		t.Fatal("assemble did not recover the deployment from the temporary directory")
	}
	checkEmpty()
	if _, err := runUniConfigCLI(t, "--uni-config", src, "set-mode", "invalid"); err == nil {
		t.Fatal("set-mode accepted an invalid mode")
	}
	checkEmpty()

	// Both keys parse, but they cannot both be files. Expansion fails partway.
	uc.OpaPolicies["idp"] = "conflicts with idp/claims.rego"
	writeTestFile(t, src, string(mustUniConfigYAML(t, uc)))
	if _, err := runUniConfigCLI(t, "--uni-config", src, "uni-config", "assemble"); err == nil {
		t.Fatal("expanded conflicting policy paths")
	}
	checkEmpty()
}

func TestUniConfigPublicOutputsRefuseSecrets(t *testing.T) {
	const value = "s3cr3t-value-for-test"
	providers := "providers:\n  - name: example\n    client_secret: " + value + "\n"
	for _, tc := range []struct {
		name, service, config, path string
	}{
		{"oauth", "oauth", providers, "services.oauth.providers[0].client_secret"},
		{"invalid oauth", "oauth", providers + "enable: [invalid]\n", "services.oauth.providers[0].client_secret"},
		{"kernel", "kernel", "idps: [{client_secret: " + value + "}]", "services.kernel.idps[0].client_secret"},
		{"operator", "", "cluster_oauth: {providers: [{client_secret: " + value + "}]}", "operator.cluster_oauth.providers[0].client_secret"},
		{"pki", "", "pki: {}", "operator.pki"},
		{"llm", "", "llm_credential: " + value, "operator.llm_credential"},
		{"registry", "", "gitlab_registry_token: " + value, "operator.gitlab_registry_token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uc, err := AssembleUniConfig(uniConfigFixture(t))
			if err != nil {
				t.Fatal(err)
			}
			if tc.service == "" {
				uc.Operator += "\n" + tc.config + "\n"
			} else {
				uc.Services[tc.service] = tc.config
			}
			if tc.name == "invalid oauth" {
				if _, err := protoOauth.ConfigFromBytes([]byte(tc.config)); err == nil {
					t.Fatal("fixture parsed as oauth.Config")
				}
			}
			check := func(name string, empty bool, err error) {
				t.Helper()
				if !empty || err == nil || !strings.Contains(err.Error(), tc.path) || strings.Contains(err.Error(), value) {
					t.Errorf("%s should return no result and a value-free error naming %s", name, tc.path)
				}
			}
			record, err := RecordUniConfig(uc)
			check("record", record == nil, err)
			view, err := RedactedUniConfig(uc)
			check("redacted", len(view) == 0, err)
			digest, err := UniConfigDigest(uc)
			check("digest", digest == "", err)

			path := filepath.Join(t.TempDir(), "input.yaml")
			writeTestFile(t, path, string(mustUniConfigYAML(t, uc)))
			for _, args := range [][]string{{"record", path}, {"show", "--redacted", path}} {
				out, err := runUniConfigCLI(t, append([]string{"uni-config"}, args...)...)
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || !bytes.Contains(out, []byte(tc.path)) {
					t.Errorf("CLI %s should exit 1 and name %s", args[0], tc.path)
				}
				if bytes.Contains(out, []byte(value)) {
					t.Errorf("CLI %s exposed a secret on stdout or stderr", args[0])
				}
			}
		})
	}
}

func TestExpandUniConfigPrivateModes(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	uc.Secrets.OauthAppleSigninKeyP8 = testAppleKey
	uc.SecretVersions["oauth_apple_signin_key_p8"] = testVersion("fleet-apple", 1)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := ExpandUniConfig(uc, dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"services/opa/idp/claims.rego", "images.yaml", "crypto.yaml", ServiceSecretsFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	err = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		want := os.FileMode(0600)
		if info.IsDir() {
			want = 0700
		}
		if got := info.Mode().Perm(); got != want {
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			t.Errorf("%s mode %04o, want %04o", rel, got, want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
