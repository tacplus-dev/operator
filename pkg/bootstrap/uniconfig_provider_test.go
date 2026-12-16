// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestFleetProviderCredentials(t *testing.T) {
	value := strings.Repeat("0123456789abcdef", 3)
	const providers = "providers:\n  - name: Example\n    enable: true\n    issuer: https://idp.example\n    client_id: browser\n    allowed_redirect_uri_prefixes: [https://app.example/]\n"
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	uc.Services["oauth"] = providers
	inject := func(input string) error {
		return assembleSecretsFromEnv(uc, "", []string{"oauth_provider_client_secrets=PROVIDERS"}, func(string) (string, bool) { return input, true })
	}
	if err := inject(`{"Example":"` + value + `"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseUniConfig(mustUniConfigYAML(t, uc)); err == nil || !strings.Contains(err.Error(), "secret_versions.oauth_provider_client_secrets") {
		t.Fatal("missing provider secret version accepted")
	}
	uc.SecretVersions["oauth_provider_client_secrets"] = testVersion("provider-credentials", 1)
	if _, err := ParseUniConfig(mustUniConfigYAML(t, uc)); err != nil {
		t.Fatal(err)
	}
	uc.SecretVersions = nil
	parsed, err := ParseUniConfig(mustUniConfigYAML(t, uc))
	if err != nil {
		t.Fatal(err)
	}
	view, err := RedactedUniConfig(parsed)
	if err != nil || bytes.Contains(view, []byte(value)) {
		t.Fatal("diagnostic output did not redact the credential")
	}
	record, err := RecordUniConfig(parsed)
	if err != nil || bytes.Contains(mustUniConfigYAML(t, record), []byte(value)) {
		t.Fatal("record did not omit the credential")
	}
	dir := filepath.Join(t.TempDir(), "expanded")
	if err := ExpandUniConfig(parsed, dir); err != nil {
		t.Fatal(err)
	}
	cfg, err := BuildKernelConfigProto(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.GetConfigs().GetOauthConfig().GetProviders()
	if len(got) != 1 || got[0].GetClientSecret() != value {
		t.Fatal("kernel did not receive exactly the configured provider secret")
	}
	uc.Services["oauth"] = providers + "  - name: Example\n    enable: false\n"
	if _, err := ParseUniConfig(mustUniConfigYAML(t, uc)); err == nil {
		t.Fatal("ambiguous provider names accepted")
	}
	uc.Services["oauth"] = providers
	for _, input := range []string{
		`{}`,
		`{"Other":"` + value + `"}`,
		`{"Example":"` + value + `","Other":"` + value + `"}`,
		`{"Example":"REDACTED"}`,
		`{"Example":"` + value + `","Example":"` + value + `"}`,
		`{"Example":` + value,
	} {
		err := inject(input)
		if err == nil {
			_, err = ParseUniConfig(mustUniConfigYAML(t, uc))
		}
		if err == nil || strings.Contains(err.Error(), value) {
			t.Fatal("missing, invalid or unbound secret was accepted or echoed")
		}
	}

	if err := inject("{}"); err != nil {
		t.Fatal(err)
	}
	for _, setting := range []string{"enable: false", "enable: true\n    client_auth: CLIENT_AUTH_FEDERATED"} {
		uc.Services["oauth"] = strings.Replace(providers, "enable: true", setting, 1)
		if _, err := ParseUniConfig(mustUniConfigYAML(t, uc)); err != nil {
			t.Fatalf("provider without client secret authentication: %v", err)
		}
	}
}
