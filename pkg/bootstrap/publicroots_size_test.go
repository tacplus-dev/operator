// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// maxSizePublicRoots returns distinct CA certificates, PEM, as many as fit
// both of PublicRootsFile's bounds: what a fleet can put in at most. Each is
// about 2 KB of PEM (the self-signed Organization is in subject and issuer),
// the size of an RSA-4096 root, so the byte bound is the one that binds.
func maxSizePublicRoots(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	for i := 0; i < maxPublicRoots; i++ {
		key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(int64(i + 1)),
			Subject:               pkix.Name{CommonName: fmt.Sprintf("Root %d", i), Organization: []string{randomHex(t, 300)}},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              inTenYears,
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		block := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
		if out.Len()+len(block) > maxPublicRootsBytes {
			break
		}
		out.WriteString(block)
	}
	return out.String()
}

func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func gzipLen(t *testing.T, data []byte) int {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Len()
}

// Every pod's bootstrap file is in the Helm values, and its ConfigMap in the
// manifest, both stored gzipped in one release Secret (Helm's secret driver,
// about 1 MiB). A set at the bounds must cost a few compressed copies, not one
// per pod: each pod's rendered set fits gzip's 32 KiB window together with the
// rest of its file, so gzip refers back to the previous pod's copy. Without
// that the growth is about one compressed copy per bootstrap file. This
// measures the values only; the manifest's ConfigMaps repeat the same shape.
func TestPublicRootsAtTheBoundsStayWithinTheReleaseBudget(t *testing.T) {
	set := maxSizePublicRoots(t)
	dir := generatedOutputFixture(t)
	without, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	writePublicRoots(t, dir, set)
	with, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	size := func(dc *DeployConfigs) int {
		values, err := yaml.Marshal(ServiceConfigValues(dc))
		if err != nil {
			t.Fatal(err)
		}
		return gzipLen(t, values)
	}
	pods := len(with.PodConfigs) + 1
	grew, one := size(with)-size(without), gzipLen(t, []byte(set))
	t.Logf("set %d bytes (%d gzipped); %d bootstrap files; gzipped values grew %d bytes", len(set), one, pods, grew)
	if grew > 3*one {
		t.Fatalf("a set at the bounds grows the gzipped values by %d bytes, more than 3 compressed copies (%d) for %d pods: the copies do not deduplicate", grew, 3*one, pods)
	}
}
