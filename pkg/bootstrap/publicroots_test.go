// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
	protoGrpcConfig "github.com/tacplus-dev/operator/tacplus/types/sys/grpcconfig"
	protoX509 "github.com/tacplus-dev/operator/tacplus/types/sys/x509"
)

// testRootPEM returns a self-signed CA certificate, PEM, valid until notAfter.
func testRootPEM(t *testing.T, cn string, notAfter time.Time) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notAfter.Add(-10 * 365 * 24 * time.Hour),
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

var inTenYears = time.Now().Add(10 * 365 * 24 * time.Hour)

// wantPublicRootEntry is how a root travels in a bootstrap file: one
// x509.X509Cert per certificate, base64url of its PEM block.
func wantPublicRootEntry(pemText string) *protoX509.X509Cert {
	return &protoX509.X509Cert{Base64: base64.RawURLEncoding.EncodeToString([]byte(pemText))}
}

func TestParsePublicRootsAcceptsCertificatesAndComments(t *testing.T) {
	a := testRootPEM(t, "Root A", inTenYears)
	b := testRootPEM(t, "Root B", inTenYears)
	text := "# Curated public roots, provenance: test\n\n" + a + "\n# Root B\n" + b
	entries, _, err := parsePublicRoots(text, time.Now())
	if err != nil {
		t.Fatalf("parsePublicRoots: %v", err)
	}
	want := []*protoX509.X509Cert{wantPublicRootEntry(a), wantPublicRootEntry(b)}
	if len(entries) != len(want) {
		t.Fatalf("%d entries, want %d", len(entries), len(want))
	}
	for i := range want {
		if !proto.Equal(entries[i], want[i]) {
			t.Errorf("entry %d = %v, want %v", i, entries[i], want[i])
		}
	}

	// An empty set is allowed (D7): no file content, or only comments.
	for _, empty := range []string{"", "# no public roots\n\n"} {
		entries, _, err := parsePublicRoots(empty, time.Now())
		if err != nil || len(entries) != 0 {
			t.Errorf("parsePublicRoots(%q) = %d entries, %v; want none, nil", empty, len(entries), err)
		}
	}
}

func TestParsePublicRootsIsStrict(t *testing.T) {
	good := testRootPEM(t, "Good Root", inTenYears)
	lines := strings.Split(strings.TrimSpace(good), "\n")
	body := strings.Join(lines[1:len(lines)-1], "\n")
	keyPEM := "-----BEGIN PRIVATE KEY-----\n" + body + "\n-----END PRIVATE KEY-----\n"
	notDER := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not a certificate")}))

	var many strings.Builder
	for range maxPublicRoots + 1 {
		many.WriteString(good)
	}

	cases := map[string]string{
		"a private key block":            good + keyPEM,
		"text outside a block":           good + "stray text\n",
		"an unterminated block":          good + strings.TrimSuffix(good, "-----END CERTIFICATE-----\n"),
		"a corrupt base64 body":          "-----BEGIN CERTIFICATE-----\n!!!!\n-----END CERTIFICATE-----\n",
		"a block that is not DER":        notDER,
		"a header inside a block":        "-----BEGIN CERTIFICATE-----\nProc-Type: 4,ENCRYPTED\n\n" + body + "\n-----END CERTIFICATE-----\n",
		"a BEGIN inside a block":         "-----BEGIN CERTIFICATE-----\n" + good,
		"more certificates than allowed": many.String(),
		"more bytes than allowed":        good + "#" + strings.Repeat("x", maxPublicRootsBytes) + "\n",
		"a comment that is not UTF-8":    good + "# \xff\n",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := parsePublicRoots(text, time.Now()); err == nil {
				t.Fatalf("parsePublicRoots accepted %s", name)
			} else if !strings.Contains(err.Error(), PublicRootsFile) {
				t.Errorf("error does not name %s: %v", PublicRootsFile, err)
			}
		})
	}
	// The positive controls: the same good root alone parses, and so does a
	// set at exactly each bound.
	if _, _, err := parsePublicRoots(good, time.Now()); err != nil {
		t.Fatalf("control: %v", err)
	}
	atCount := strings.Repeat(good, maxPublicRoots)
	if entries, _, err := parsePublicRoots(atCount, time.Now()); err != nil || len(entries) != maxPublicRoots {
		t.Fatalf("exactly %d certificates: %d entries, %v", maxPublicRoots, len(entries), err)
	}
	atBytes := good + "#" + strings.Repeat("x", maxPublicRootsBytes-len(good)-2) + "\n"
	if _, _, err := parsePublicRoots(atBytes, time.Now()); err != nil || len(atBytes) != maxPublicRootsBytes {
		t.Fatalf("exactly %d bytes (%d): %v", maxPublicRootsBytes, len(atBytes), err)
	}
}

// An expired root is never an error (plan-1300 §8): it is kept and named, so
// assemble can warn, and the chassis skips it at boot. Refusing one is the
// fleet's roots-file check, on the PR that changes the file.
func TestParsePublicRootsExpiry(t *testing.T) {
	expired := testRootPEM(t, "Expired Root", time.Now().Add(-time.Hour))
	valid := testRootPEM(t, "Valid Root", inTenYears)
	entries, names, err := parsePublicRoots(valid+expired, time.Now())
	if err != nil || len(entries) != 2 {
		t.Fatalf("a valid and an expired root = %d entries, %v; want 2, nil", len(entries), err)
	}
	if len(names) != 1 || !strings.Contains(names[0], "Expired Root") || !strings.Contains(names[0], "expired") {
		t.Fatalf("expired = %q, want the one expired root named", names)
	}
	if _, names, err := parsePublicRoots(valid, time.Now()); err != nil || len(names) != 0 {
		t.Fatalf("a valid root: expired = %q, %v; want none", names, err)
	}
}

func writePublicRoots(t *testing.T, dir, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, PublicRootsFile), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAssembleCarriesPublicRootsThroughTheUniConfig(t *testing.T) {
	dir := uniConfigFixture(t)
	text := "# provenance: test\n" + testRootPEM(t, "Root A", inTenYears)
	writePublicRoots(t, dir, text)

	uc, err := AssembleUniConfig(dir)
	if err != nil {
		t.Fatalf("AssembleUniConfig: %v", err)
	}
	if uc.GetPublicRootCerts() != text {
		t.Fatalf("public_root_certs = %q, want public-roots.pem verbatim", uc.GetPublicRootCerts())
	}
	record, err := RecordUniConfig(uc)
	if err != nil {
		t.Fatal(err)
	}
	if record.GetPublicRootCerts() != text {
		t.Errorf("the record drops public_root_certs; it is public and the record keeps it")
	}
	// The digest names the deployment, so a change of roots changes it.
	digest, err := UniConfigDigest(uc)
	if err != nil {
		t.Fatal(err)
	}
	other := proto.Clone(uc).(*protoOperatorV1.UniConfig)
	other.PublicRootCerts = ""
	if otherDigest, err := UniConfigDigest(other); err != nil || otherDigest == digest {
		t.Errorf("the digest does not change with public_root_certs (%s, %v)", otherDigest, err)
	}

	parsed, err := ParseUniConfig(mustUniConfigYAML(t, uc))
	if err != nil {
		t.Fatalf("ParseUniConfig: %v", err)
	}
	out := filepath.Join(t.TempDir(), "work")
	if err := ExpandUniConfig(parsed, out); err != nil {
		t.Fatalf("ExpandUniConfig: %v", err)
	}
	if got := string(readBytes(t, filepath.Join(out, PublicRootsFile))); got != text {
		t.Errorf("expanded %s = %q, want %q", PublicRootsFile, got, text)
	}

	// No file: no set, and no file after expansion.
	dir = uniConfigFixture(t)
	uc, err = AssembleUniConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if uc.GetPublicRootCerts() != "" {
		t.Errorf("public_root_certs = %q without %s", uc.GetPublicRootCerts(), PublicRootsFile)
	}
	out = filepath.Join(t.TempDir(), "work")
	if err := ExpandUniConfig(uc, out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, PublicRootsFile)); !os.IsNotExist(err) {
		t.Errorf("expansion wrote %s for an empty set (err %v)", PublicRootsFile, err)
	}
}

func TestAssembleRefusesAMalformedPublicRootSet(t *testing.T) {
	dir := uniConfigFixture(t)
	writePublicRoots(t, dir, "-----BEGIN CERTIFICATE-----\n!!!!\n-----END CERTIFICATE-----\n")
	if _, err := AssembleUniConfig(dir); err == nil || !strings.Contains(err.Error(), PublicRootsFile) {
		t.Fatalf("AssembleUniConfig with a malformed root: err = %v, want one naming %s", err, PublicRootsFile)
	}
}

// uni-config assemble never refuses an expired root, so an expiring root never
// blocks every deploy (plan-1300 §8): it warns on stderr, naming the root, and
// carries the set verbatim; services skip the root at boot.
func TestUniConfigAssembleWarnsOfAnExpiredPublicRoot(t *testing.T) {
	dir := uniConfigFixture(t)
	text := testRootPEM(t, "Valid Root", inTenYears) + testRootPEM(t, "Expired Root", time.Now().Add(-time.Hour))
	writePublicRoots(t, dir, text)

	cmd := exec.Command(os.Args[0], "-test.run=^TestUniConfigCLIProcess$", "--", "--dir", dir, "uni-config", "assemble")
	cmd.Env = append(os.Environ(), "OPERATOR_TEST_UNICONFIG_CLI=1")
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("uni-config assemble with an expired root: %v\n%s", err, stderr.String())
	}
	uc, err := ParseUniConfig([]byte(stdout.String()))
	if err != nil {
		t.Fatal(err)
	}
	if uc.GetPublicRootCerts() != text {
		t.Fatalf("public_root_certs = %q, want public-roots.pem verbatim", uc.GetPublicRootCerts())
	}
	warning := stderr.String()
	if !strings.Contains(warning, PublicRootsFile) || !strings.Contains(warning, "Expired Root") || strings.Contains(warning, "Valid Root") {
		t.Fatalf("stderr = %q, want a warning naming %s's expired root, and only it", warning, PublicRootsFile)
	}
}

func TestParseUniConfigRefusesMalformedPublicRoots(t *testing.T) {
	uc, err := AssembleUniConfig(uniConfigFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	uc.PublicRootCerts = "not a PEM file\n"
	if _, err := ParseUniConfig(mustUniConfigYAML(t, uc)); err == nil || !strings.Contains(err.Error(), PublicRootsFile) {
		t.Fatalf("ParseUniConfig of a malformed public_root_certs: err = %v, want one naming %s", err, PublicRootsFile)
	}
	// An expired root in an assembled document still parses: the chassis
	// skips it.
	uc.PublicRootCerts = testRootPEM(t, "Expired Root", time.Now().Add(-time.Hour))
	if _, err := ParseUniConfig(mustUniConfigYAML(t, uc)); err != nil {
		t.Fatalf("ParseUniConfig of an expired root: %v", err)
	}
}

// Every pod's bootstrap file that the chassis reads as grpcconfig.Config
// carries the fleet's set, and the operator's own; kernel's bootstrap is a
// kernel.Config, which has no public_root_certs field.
func TestEveryServiceBootstrapCarriesThePublicRoots(t *testing.T) {
	a := testRootPEM(t, "Root A", inTenYears)
	b := testRootPEM(t, "Root B", inTenYears)
	dir := generatedOutputFixture(t)
	writePublicRoots(t, dir, a+b)

	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatalf("BuildDeployConfigs: %v", err)
	}
	want := []*protoX509.X509Cert{wantPublicRootEntry(a), wantPublicRootEntry(b)}
	bootstraps := map[string][]byte{"operator": dc.OperatorBootstrapConfig}
	for name, data := range dc.PodConfigs {
		bootstraps[name] = data
	}
	for _, name := range []string{"echo0", "gateway0", "eventbus0", "oauth0", "opa0", "stratum-people0", "redo0", "tasks0", "operator"} {
		if bootstraps[name] == nil {
			t.Fatalf("no bootstrap file for %s", name)
		}
	}
	for name, data := range bootstraps {
		cfg, err := protoGrpcConfig.ConfigFromBytes(data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := cfg.GetPublicRootCerts()
		if len(got) != len(want) {
			t.Errorf("%s: %d public roots, want %d", name, len(got), len(want))
			continue
		}
		for i := range want {
			if !proto.Equal(got[i], want[i]) {
				t.Errorf("%s: public root %d = %v, want %v", name, i, got[i], want[i])
			}
		}
	}
	if err := ValidateDeployConfigs(dc); err != nil {
		t.Fatalf("ValidateDeployConfigs: %v", err)
	}

	// Without the file every bootstrap file carries an empty set.
	dc, err = BuildDeployConfigs(generatedOutputFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range dc.PodConfigs {
		cfg, err := protoGrpcConfig.ConfigFromBytes(data)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(cfg.GetPublicRootCerts()); n != 0 {
			t.Errorf("%s: %d public roots without %s", name, n, PublicRootsFile)
		}
	}
}

// The deploy path refuses a malformed file a config directory holds directly
// (no assemble ran: local generate, or a hand-edited directory).
func TestBuildDeployConfigsRefusesMalformedPublicRoots(t *testing.T) {
	dir := generatedOutputFixture(t)
	writePublicRoots(t, dir, "stray text\n")
	if _, err := BuildDeployConfigs(dir); err == nil || !strings.Contains(err.Error(), PublicRootsFile) {
		t.Fatalf("BuildDeployConfigs with a malformed %s: err = %v", PublicRootsFile, err)
	}
}

// A root that expired after assembly never stops a deploy: the deploy path
// renders it, and the chassis skips it at boot.
func TestBuildDeployConfigsKeepsAnExpiredPublicRoot(t *testing.T) {
	dir := generatedOutputFixture(t)
	writePublicRoots(t, dir, testRootPEM(t, "Expired Root", time.Now().Add(-time.Hour)))
	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatalf("BuildDeployConfigs with an expired root: %v", err)
	}
	cfg, err := protoGrpcConfig.ConfigFromBytes(dc.PodConfigs["oauth0"])
	if err != nil {
		t.Fatal(err)
	}
	if n := len(cfg.GetPublicRootCerts()); n != 1 {
		t.Fatalf("oauth0: %d public roots, want the expired one rendered", n)
	}
}
