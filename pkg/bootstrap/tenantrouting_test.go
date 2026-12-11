// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestTenantRoutingTable(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "operator.yaml"), "tenants: [gamma, beta, alpha]\n")
	writeTestFile(t, filepath.Join(dir, "tenants", "alpha", "oauth.yaml"), `claim_matchers:
  - provider_issuer_url: https://accounts.google.com
    claim_key: email_domain
    claim_value: acme.example
  - provider_issuer_url: https://idp.example/realms/google
    claim_key: email_domain
    claim_value: alpha.test
providers:
  - enable: true
    issuer_url: https://shared.example
    client_id: alpha-web
`)
	writeTestFile(t, filepath.Join(dir, "tenants", "beta", "oauth.yaml"), `claim_matchers:
  - provider_issuer_url: https://login.microsoftonline.com/common/v2.0
    claim_key: tid
    claim_value: 12345678-abcd-4321-abcd-123456789abc
  - provider_issuer_url: https://idp.example/realms/microsoft
    claim_key: email_domain
    claim_value: beta.test
providers:
  - enable: true
    issuer_url: https://beta.example
    client_id: beta-web
    client_secret: sekrit-must-not-print
  - enable: true
    issuer_url: https://beta.example
    client_id: beta-mobile
`)
	writeTestFile(t, filepath.Join(dir, "tenants", "gamma", "oauth.yaml"), `providers:
  - enable: true
    issuer_url: https://shared.example
    client_id: gamma-web
`)

	wantLines := []string{
		`{"match":"claim","issuer":"https://accounts.google.com","claim_key":"email_domain","claim_value":"acme.example","namespace":"/tenants/alpha"}`,
		`{"match":"issuer","issuer":"https://beta.example","namespace":"/tenants/beta"}`,
		`{"match":"issuer_audience","issuer":"https://beta.example","client_id":"beta-mobile","namespace":"/tenants/beta"}`,
		`{"match":"issuer_audience","issuer":"https://beta.example","client_id":"beta-web","namespace":"/tenants/beta"}`,
		`{"match":"claim","issuer":"https://idp.example/realms/google","claim_key":"email_domain","claim_value":"alpha.test","namespace":"/tenants/alpha"}`,
		`{"match":"claim","issuer":"https://idp.example/realms/microsoft","claim_key":"email_domain","claim_value":"beta.test","namespace":"/tenants/beta"}`,
		`{"match":"claim","issuer":"https://login.microsoftonline.com/common/v2.0","claim_key":"tid","claim_value":"12345678-abcd-4321-abcd-123456789abc","namespace":"/tenants/beta"}`,
		`{"match":"issuer_audience","issuer":"https://shared.example","client_id":"alpha-web","namespace":"/tenants/alpha"}`,
		`{"match":"issuer_audience","issuer":"https://shared.example","client_id":"gamma-web","namespace":"/tenants/gamma"}`,
	}
	want := make([]TenantRoute, len(wantLines))
	for i, line := range wantLines {
		if err := json.Unmarshal([]byte(line), &want[i]); err != nil {
			t.Fatal(err)
		}
	}
	routes, err := TenantRoutingTable(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(routes, want) {
		t.Fatalf("routes = %+v, want %+v", routes, want)
	}

	idps, err := LoadTenantIdps(dir)
	if err != nil {
		t.Fatal(err)
	}
	rego := tenantNamespaceRego(idps)
	if count := strings.Count(rego, "\nnamespace := "); count != len(routes) {
		t.Fatalf("rendered %d namespace rules for %d routes", count, len(routes))
	}
	for _, r := range routes {
		body := fmt.Sprintf("input.claims.origin_iss == %q", r.Issuer)
		switch r.Match {
		case "claim":
			body = fmt.Sprintf("input.claims.provider_iss == %q\n\tinput.claims[%q] == %q", r.Issuer, r.ClaimKey, r.ClaimValue)
		case "issuer_audience":
			body += fmt.Sprintf("\n\taud_matches(%q)", r.ClientID)
		}
		block := fmt.Sprintf("\nnamespace := %q if {\n\t%s\n}\n", r.Namespace, body)
		if n := strings.Count(rego, block); n != 1 {
			t.Errorf("found %d copies of rule, want one: %s", n, block)
		}
	}

	wantOutput := strings.Join(wantLines, "\n") + "\n"
	for i := 0; i < 2; i++ {
		out, err := runUniConfigCLI(t, "--dir", dir, "tenant-routing")
		if err != nil {
			t.Fatalf("tenant-routing: %v\n%s", err, out)
		}
		if bytes.Contains(out, []byte("sekrit")) {
			t.Fatal("tenant-routing printed a client secret")
		}
		if string(out) != wantOutput {
			t.Fatalf("tenant-routing run %d = %q, want %q", i+1, out, wantOutput)
		}
	}
}

func TestTenantRoutingTableLoadErrors(t *testing.T) {
	for _, tc := range []struct{ domain, message string }{
		{"acme.example", "claimed by both"},
		{"gmail.com", "public mail domain"},
	} {
		t.Run(tc.domain, func(t *testing.T) {
			dir := t.TempDir()
			writeTestFile(t, filepath.Join(dir, "operator.yaml"), "tenants: [alpha, beta]\n")
			for _, tenant := range []string{"alpha", "beta"} {
				writeTestFile(t, filepath.Join(dir, "tenants", tenant, "oauth.yaml"),
					emailDomainMatcher("https://accounts.google.com", tc.domain))
			}
			_, want := LoadTenantIdps(dir)
			if want == nil || !strings.Contains(want.Error(), tc.message) {
				t.Fatalf("LoadTenantIdps error = %v, want %q", want, tc.message)
			}
			if _, err := TenantRoutingTable(dir); err == nil || err.Error() != want.Error() {
				t.Errorf("TenantRoutingTable error = %v, want %v", err, want)
			}
			out, err := runUniConfigCLI(t, "--dir", dir, "tenant-routing")
			if err == nil || !strings.Contains(string(out), "Error: "+want.Error()+"\n") {
				t.Errorf("tenant-routing returned %v and %q, want %v", err, out, want)
			}
		})
	}
}
