// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"

	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
)

type uniConfigSentinels map[string]string

func randomTestHex(t *testing.T, size int) string {
	t.Helper()
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func (s uniConfigSentinels) plant(t *testing.T, name string) string {
	t.Helper()
	value := "SENTINEL-" + name + "-" + randomTestHex(t, 24)
	s[name] = value
	return value
}

func (s uniConfigSentinels) check(t *testing.T, path string, data []byte) {
	t.Helper()
	for _, name := range sortedKeys(s) {
		if bytes.Contains(data, []byte(s[name])) {
			t.Errorf("%s contains %s", path, name)
		}
	}
}

func (s uniConfigSentinels) checkError(t *testing.T, path string, err error) {
	t.Helper()
	if err != nil {
		s.check(t, path, []byte(err.Error()))
	}
}

func (s uniConfigSentinels) appliedYAML(t *testing.T, uc *protoOperatorV1.UniConfig) []byte {
	t.Helper()
	data := mustUniConfigYAML(t, uc)
	for name, value := range s {
		if !bytes.Contains(data, []byte(value)) {
			t.Fatalf("applied YAML is missing %s", name)
		}
	}
	return data
}

func TestUniConfigRedactionPaths(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	s := uniConfigSentinels{}
	uc.Secrets.OauthAppleSigninKeyP8 = s.plant(t, "apple-key")
	uc.SecretVersions["oauth_apple_signin_key_p8"] = testVersion("fleet-apple", 2)
	crypto, err := protoOperator.ConfigFromBytes([]byte(uc.Secrets.Crypto))
	if err != nil {
		t.Fatal("cannot read fixture crypto")
	}
	crypto.LlmCredential = s.plant(t, "crypto-llm")
	cryptoYAML, err := protoOperator.ConfigToYAML(crypto)
	if err != nil {
		t.Fatal("cannot serialize fixture crypto")
	}
	uc.Secrets.Crypto = string(cryptoYAML)
	uc.Services["gateway"] += fmt.Sprintf("external_key_pem: %s\nexternal_cert_pem: %s\n# %s\n",
		s.plant(t, "gateway-key"), "public-test-certificate", s.plant(t, "gateway-comment"))
	// The kernel loader decodes this entire scalar as a base64 Key document.
	// Use the encoded, randomly generated value as the sentinel on the wire.
	s["kernel-key"] = base64.StdEncoding.EncodeToString([]byte("base64: " + newTestAppleKey() + "\n"))
	uc.Services["kernel"] = fmt.Sprintf("tls: {cert: %s, key: %s}\n", s.plant(t, "kernel-cert"), s["kernel-key"])
	uc.Services["myapp"] = "api_password: " + s.plant(t, "myapp-password") + "\n"

	t.Run("services", func(t *testing.T) {
		data := s.appliedYAML(t, uc)
		if _, err := ParseUniConfig(data); err != nil {
			s.checkError(t, "ParseUniConfig", err)
			t.Fatal("ParseUniConfig refused the applied service fixture")
		}
		checkUniConfigOutputPaths(t, uc, data, s, false)
		t.Run("digest_identifies_public_gateway_config", func(t *testing.T) {
			changed := proto.CloneOf(uc)
			changed.Services["gateway"] = strings.Replace(changed.Services["gateway"], "public-test-certificate", "another-certificate", 1)
			before, err1 := UniConfigDigest(uc)
			after, err2 := UniConfigDigest(changed)
			s.check(t, "UniConfigDigest/original", []byte(before))
			s.check(t, "UniConfigDigest/changed", []byte(after))
			s.checkError(t, "UniConfigDigest/original", err1)
			s.checkError(t, "UniConfigDigest/changed", err2)
			if err1 != nil || err2 != nil || before == after {
				t.Error("changing the public gateway certificate must change the digest")
			}
		})
	})

	t.Run("operator_tls", func(t *testing.T) {
		withTLS := proto.CloneOf(uc)
		op, err := UniConfigOperator(withTLS)
		if err != nil {
			t.Fatal("cannot read fixture operator")
		}
		op.Tls = &protoOperator.TLSConfig{Ca: proto.CloneOf(crypto.GetPki().GetRootCa())}
		op.Tls.Ca.Key.Base64 = s.plant(t, "operator-ca-key")
		if proto.Equal(op, protoOperator.RedactConfig(op)) {
			t.Fatal("generated operator redactor did not change the fixture")
		}
		opYAML, err := protoOperator.ConfigToYAML(op)
		if err != nil {
			t.Fatal("cannot serialize operator TLS fixture")
		}
		withTLS.Operator = string(opYAML)
		data := s.appliedYAML(t, withTLS)
		// The original parser accepts this fixture. A parser enforcing the
		// operator.tls boundary may reject it before a CLI command runs.
		if _, err := ParseUniConfig(data); err != nil {
			s.checkError(t, "ParseUniConfig", err)
			if !strings.Contains(err.Error(), "operator.tls") {
				t.Fatal("ParseUniConfig refused the fixture for an unexpected reason")
			}
		}
		checkUniConfigOutputPaths(t, withTLS, data, s, true)
	})
}

func checkUniConfigOutputPaths(t *testing.T, uc *protoOperatorV1.UniConfig, data []byte, s uniConfigSentinels, operatorTLS bool) {
	t.Helper()
	for _, tc := range []struct {
		name   string
		render func(*protoOperatorV1.UniConfig) ([]byte, error)
	}{
		{"RedactedUniConfig", RedactedUniConfig},
		{"RecordUniConfig", func(input *protoOperatorV1.UniConfig) ([]byte, error) {
			r, err := RecordUniConfig(input)
			if r == nil {
				return nil, err
			}
			return mustUniConfigYAML(t, r), err
		}},
		{"UniConfigDigest", func(input *protoOperatorV1.UniConfig) ([]byte, error) {
			digest, err := UniConfigDigest(input)
			return []byte(digest), err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tc.render(proto.CloneOf(uc))
			s.check(t, tc.name, out)
			s.checkError(t, tc.name+"/error", err)
			if operatorTLS {
				if err == nil || !strings.Contains(err.Error(), "operator.tls") || len(out) != 0 {
					t.Error("expected refusal naming operator.tls")
				}
				return
			}
			if err != nil || len(out) == 0 {
				t.Fatal("expected output for the applied service fixture")
			}
			if tc.name == "UniConfigDigest" {
				return
			}
			t.Run("deterministic", func(t *testing.T) {
				again, err := tc.render(proto.CloneOf(uc))
				s.checkError(t, tc.name+"/second/error", err)
				if err != nil || !bytes.Equal(out, again) {
					s.check(t, tc.name+"/second", again)
					t.Error("repeated calls must produce identical bytes")
				}
			})
			checkUniConfigServiceView(t, uc, out, s)
		})
	}

	dir := t.TempDir()
	applied := filepath.Join(dir, "applied.yaml")
	writeTestFile(t, applied, string(data))
	var record []byte
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"show_redacted", []string{"uni-config", "show", "--redacted"}},
		{"record", []string{"uni-config", "record"}},
		{"digest", []string{"uni-config", "digest"}},
		{"validate", []string{"validate"}},
	} {
		t.Run("CLI/"+tc.name, func(t *testing.T) {
			out, err := runUniConfigCLI(t, append(tc.args, applied)...)
			s.check(t, tc.name+"/stdout+stderr", out)
			if !operatorTLS && tc.name != "validate" && (err != nil || len(out) == 0) {
				t.Fatal("expected CLI output for the applied service fixture")
			}
			if tc.name == "record" && err == nil && len(out) > 0 {
				record = out
			}
		})
	}
	if record != nil {
		t.Run("CLI/validate_record", func(t *testing.T) {
			path := filepath.Join(dir, "record.yaml")
			writeTestFile(t, path, string(record))
			out, _ := runUniConfigCLI(t, "validate", "--record", path)
			s.check(t, "validate_record/stdout+stderr", out)
		})
	}
	t.Run("useUniConfigSecret", func(t *testing.T) {
		err, entries := checkUniConfigSecretDiagnostics(t, data, s)
		if !operatorTLS && (err != nil || entries == 0) {
			t.Error("the applied service fixture must reach the Secret load log")
		}
	})
}

func checkUniConfigSecretDiagnostics(t *testing.T, data []byte, s uniConfigSentinels) (error, int) {
	t.Helper()
	get := func(context.Context, string, string) (*corev1.Secret, error) {
		return &corev1.Secret{Data: map[string][]byte{UniConfigSecretKey: data}}, nil
	}
	core, logs := observer.New(zap.DebugLevel)
	_, _, err := useUniConfigSecret(t.Context(), get, "schematic", t.TempDir(), filepath.Join(t.TempDir(), "expand"), zap.New(core))
	s.checkError(t, "useUniConfigSecret/error", err)
	encoder := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
	for _, entry := range logs.All() {
		line, err := encoder.EncodeEntry(entry.Entry, entry.Context)
		if err != nil {
			t.Fatal("cannot encode observed log entry")
		}
		s.check(t, "useUniConfigSecret/log", line.Bytes())
		line.Free()
	}
	return err, logs.Len()
}

func checkUniConfigServiceView(t *testing.T, applied *protoOperatorV1.UniConfig, out []byte, s uniConfigSentinels) {
	t.Helper()
	view, err := protoOperatorV1.UniConfigFromBytes(out)
	if err != nil {
		t.Fatal("cannot decode service view")
	}
	if view.Operator == "" || !maps.Equal(view.OpaPolicies, applied.OpaPolicies) || !maps.Equal(view.SecretVersions, applied.SecretVersions) {
		t.Error("expected operator, OPA policies and secret versions in the view")
	}
	t.Run("cannot_apply", func(t *testing.T) {
		_, err := ParseUniConfig(out)
		s.checkError(t, "ParseUniConfig/view", err)
		if err == nil {
			t.Error("ParseUniConfig accepted a public view")
		}
	})
	for _, service := range []string{"gateway", "kernel", "myapp"} {
		t.Run(service, func(t *testing.T) {
			value := view.Services[service]
			if service == "gateway" {
				holder, err := parseServiceConfig(serviceConfigField(service), value)
				if err != nil {
					t.Fatal(err)
				}
				gw := holder.GetGatewayConfig()
				if gw.GetExternalCertPem() != "public-test-certificate" || gw.GetExternalKeyPem() != "REDACTED" || !gw.GetExternalKeyPemRedacted() {
					t.Error("gateway must retain the public certificate and mark the private key redacted")
				}
			} else if !strings.Contains(strings.ToLower(value), "omitted") || !strings.Contains(value, service) {
				t.Errorf("expected an omission notice naming %s", service)
			}
			// Isolate this service in a complete applied document. Missing
			// secrets or another service must not mask an applicable marker.
			restored := proto.CloneOf(applied)
			restored.Services[service] = value
			_, err := ParseUniConfig(mustUniConfigYAML(t, restored))
			s.checkError(t, "ParseUniConfig/"+service, err)
			if err == nil {
				t.Errorf("ParseUniConfig accepted the public value for %s", service)
			}
		})
	}
}

func TestUniConfigWrongTypeDiagnostics(t *testing.T) {
	for _, field := range []string{"services.gateway.enable_http", "services.kernel.key_rotation_interval_seconds", "operator.fqdn"} {
		t.Run(field, func(t *testing.T) {
			// yaml.v3 abbreviates long scalar values in type errors. A short,
			// nonnumeric marker lets bytes.Contains detect the actual leak.
			value := "x" + randomTestHex(t, 4)
			s := uniConfigSentinels{field: value}
			data := editUniConfig(t, func(doc map[string]any) {
				switch field {
				case "services.gateway.enable_http":
					child(doc, "services")["gateway"] = "enable_http: " + value
				case "services.kernel.key_rotation_interval_seconds":
					child(doc, "services")["kernel"] = "key_rotation_interval_seconds: " + value
				case "operator.fqdn":
					child(doc, "operator")["fqdn"] = []string{value}
				}
			})
			if !bytes.Contains(data, []byte(value)) {
				t.Fatalf("applied YAML is missing %s", field)
			}
			t.Run("ParseUniConfig", func(t *testing.T) {
				_, err := ParseUniConfig(data)
				s.checkError(t, "ParseUniConfig/error", err)
				// Service types may be checked later when the deployment builds.
				if field == "operator.fqdn" && err == nil {
					t.Error("accepted a sequence for operator.fqdn")
				}
			})
			t.Run("ValidateUniConfig", func(t *testing.T) {
				err := ValidateUniConfig(data)
				if err == nil {
					t.Fatal("accepted a wrongly typed leaf")
				}
				s.checkError(t, "ValidateUniConfig/error", err)
			})
			t.Run("useUniConfigSecret", func(t *testing.T) {
				if err, _ := checkUniConfigSecretDiagnostics(t, data, s); err == nil {
					t.Error("loaded a Secret with a wrongly typed leaf")
				}
			})
		})
	}
}

func TestUniConfigShowsTypedServiceWithoutStringLeaves(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	uc.Operator += "# private operator comment\n"
	uc.Services = map[string]string{"gateway": "enable_http: false\nenable_http3: true # private service comment\n"}
	record, err := RecordUniConfig(uc)
	if err != nil {
		t.Fatal(err)
	}
	data, err := RedactedUniConfig(uc)
	if err != nil {
		t.Fatal(err)
	}
	view, err := protoOperatorV1.UniConfigFromBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	for name, public := range map[string]*protoOperatorV1.UniConfig{"record": record, "view": view} {
		if public.Services["gateway"] != "enable_http3: true\n" {
			t.Errorf("%s did not show gateway's typed config", name)
		}
		if strings.Contains(public.Operator, "private operator comment") {
			t.Errorf("%s kept the operator comment", name)
		}
	}
	restored := proto.CloneOf(record)
	restored.Secrets = uc.Secrets
	if _, err := ParseUniConfig(mustUniConfigYAML(t, restored)); err != nil {
		t.Fatalf("applying the record with its secrets restored: %v", err)
	}
}

func TestUniConfigGeneratedServiceRedactor(t *testing.T) {
	for name, want := range map[string]bool{"operator": true, "gateway": true} {
		fd := serviceConfigField(name)
		if fd == nil {
			t.Fatalf("no Config for services.%s", name)
		}
		if got := hasServiceRedactor(fd); got != want {
			t.Errorf("hasServiceRedactor(%s) = %v, want %v", name, got, want)
		}
	}
}

func TestUniConfigOmissionIsIdempotent(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	uc.Services["myapp"] = "password: private\n"
	record, err := RecordUniConfig(uc)
	if err != nil {
		t.Fatal(err)
	}
	want := "# omitted: no generated redactor covers services.myapp, so its YAML is not shown (fail closed); sha256:" + sha256Hex(uc.Services["myapp"]) + "\n"
	if record.Services["myapp"] != want {
		t.Fatal("expected the omission notice with the sha256 of services.myapp's raw text")
	}
	again, err := publicUniConfig(record)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(again, record) {
		t.Error("making a record public changed it")
	}
	appliedDigest, err := UniConfigDigest(uc)
	if err != nil {
		t.Fatal(err)
	}
	recordDigest, err := UniConfigDigest(record)
	if err != nil {
		t.Fatal(err)
	}
	if appliedDigest != recordDigest {
		t.Error("the applied document and its record have different digests")
	}
}

func TestParseUniConfigOmittedService(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	uc.Services = map[string]string{"myapp": "api_password: private\n"}
	record, err := RecordUniConfig(uc)
	if err != nil {
		t.Fatal(err)
	}
	data := mustUniConfigYAML(t, record)
	if _, err := ParseUniConfigRecord(data); err != nil {
		t.Fatalf("parsing a record with an omitted service: %v", err)
	}
	if _, err := ParseUniConfig(data); err == nil || !strings.Contains(err.Error(), "services.myapp was omitted") {
		t.Fatalf("applying the record: got %v, want refusal naming services.myapp", err)
	}
}

func TestParseUniConfigRejectsRedactedGatewayKey(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	uc.Services["gateway"] = "external_key_pem: private\n"
	record, err := RecordUniConfig(uc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseUniConfigRecord(mustUniConfigYAML(t, record)); err != nil {
		t.Fatalf("reading a public gateway record: %v", err)
	}
	for _, fragment := range []string{
		record.Services["gateway"],
		"external_key_pem: REDACTED\n",
		"external_key_pem: |\n  REDACTED\n",
		"external_key_pem_redacted: true\n",
		"external_key_pem: private\nexternal_key_pem_redacted: true\n",
	} {
		uc.Services["gateway"] = fragment
		if _, err := ParseUniConfig(mustUniConfigYAML(t, uc)); err == nil || !strings.Contains(err.Error(), "services.gateway.external_key_pem") {
			t.Fatalf("expected refusal naming the private key field, got %v", err)
		}
	}
}

func TestUniConfigUntrustedOmissionNotice(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	s := uniConfigSentinels{}
	sentinel := s.plant(t, "omission")
	uc.Services = map[string]string{
		"myapp":   uniConfigOmittedPrefix + sentinel,
		"another": omittedServiceConfig("myapp", "private"),
		"extra":   omittedServiceConfig("extra", "private") + "# " + sentinel,
	}
	record, err := RecordUniConfig(uc)
	if err != nil {
		s.checkError(t, "RecordUniConfig", err)
		t.Fatal("expected a record for untyped services")
	}
	data, err := RedactedUniConfig(uc)
	if err != nil {
		s.checkError(t, "RedactedUniConfig", err)
		t.Fatal("expected a view for untyped services")
	}
	s.check(t, "record", mustUniConfigYAML(t, record))
	s.check(t, "view", data)
	view, err := protoOperatorV1.UniConfigFromBytes(data)
	if err != nil {
		t.Fatal("cannot decode view")
	}
	for name, raw := range uc.Services {
		want := omittedServiceConfig(name, raw)
		if record.Services[name] != want || view.Services[name] != want {
			t.Errorf("expected a new omission notice for services.%s in both record and view", name)
		}
	}

	// A forged prefix must not bypass type checking when parsing a record.
	record.Services["gateway"] = uniConfigOmittedPrefix + "comment\nenable_http: " + sentinel
	_, err = ParseUniConfigRecord(mustUniConfigYAML(t, record))
	s.checkError(t, "ParseUniConfigRecord", err)
	if err == nil || !strings.Contains(err.Error(), "services.gateway") {
		t.Error("expected a type error naming services.gateway")
	}
}

func TestUniConfigOperatorServiceSecrets(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ field, yaml string }{
		{"llm_credential", "llm_credential: %s"},
		{"gitlab_registry_token", "gitlab_registry_token: %s"},
		{"cluster_oauth.providers[0].client_secret", "cluster_oauth: {providers: [{client_secret: %s}]}"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			s := uniConfigSentinels{}
			path := "services.operator." + tc.field
			uc.Services["operator"] = fmt.Sprintf(tc.yaml, s.plant(t, "operator-service"))
			data := s.appliedYAML(t, uc)
			_, recordErr := RecordUniConfig(uc)
			_, viewErr := RedactedUniConfig(uc)
			_, digestErr := UniConfigDigest(uc)
			_, parseErr := ParseUniConfig(data)
			for name, err := range map[string]error{
				"RecordUniConfig": recordErr, "RedactedUniConfig": viewErr,
				"UniConfigDigest": digestErr, "ParseUniConfig": parseErr,
			} {
				s.checkError(t, name, err)
				if err == nil || !strings.Contains(err.Error(), path) {
					t.Errorf("%s: expected refusal naming %s", name, path)
				}
			}
		})
	}
}
