// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	protoX509 "github.com/tacplus-dev/operator/tacplus/types/sys/x509"
)

// PublicRootsFile is the fleet's curated public root CAs (tacplus#1300), PEM,
// beside operator.yaml in the config directory. It is the one fleet-level
// source of every service's grpcconfig.Config.public_root_certs, the set a
// service's typed HTTP client trusts on load_pub_default_certs(). The fleet's
// pipeline places it; a fleet without it gives its services an empty set.
const PublicRootsFile = "public-roots.pem"

const (
	// maxPublicRoots bounds the certificates in PublicRootsFile: a curated
	// set, well under grpcconfig.Config.public_root_certs' 256 entries.
	maxPublicRoots = 16
	// maxPublicRootsBytes bounds PublicRootsFile, as UniConfig.public_root_certs'
	// assert_max_size does. Every pod's bootstrap file carries the set, in the
	// Helm values and again in its ConfigMap, all in one gzipped release Secret
	// (about 1 MiB). At this size a pod's rendered set (about 22 KB of
	// base64url) fits gzip's 32 KiB window with the rest of its file, so gzip
	// refers back to the previous pod's copy instead of storing each one
	// (TestPublicRootsAtTheBoundsStayWithinTheReleaseBudget). About 8 roots
	// the size of an RSA-4096 one.
	maxPublicRootsBytes = 16384
)

const (
	pemBeginCertificate = "-----BEGIN CERTIFICATE-----"
	pemEndCertificate   = "-----END CERTIFICATE-----"
)

// parsePublicRoots parses PublicRootsFile's text (UTF-8) strictly and returns one
// x509.X509Cert per certificate, base64url of its PEM block, as the chassis
// reads grpcconfig.Config.public_root_certs. Outside a CERTIFICATE block only
// blank lines and # comment lines are allowed; any other block, stray text, a
// block with headers, or a block that does not decode to one DER certificate
// fails the whole set. A root expired at now is kept, and named in the second
// result: the chassis skips it at boot with a warning, and assemble warns of
// it, so an expiring root never stops assembly or a deploy. Refusing an
// expired root is the fleet's roots-file check, on the PR that changes the
// file (plan-1300 §8).
func parsePublicRoots(text string, now time.Time) ([]*protoX509.X509Cert, []string, error) {
	if len(text) > maxPublicRootsBytes {
		return nil, nil, fmt.Errorf("%s: %d bytes, more than %d", PublicRootsFile, len(text), maxPublicRootsBytes)
	}
	// The text travels in a proto string field, which must be UTF-8.
	if !utf8.ValidString(text) {
		return nil, nil, fmt.Errorf("%s: not UTF-8", PublicRootsFile)
	}
	var entries []*protoX509.X509Cert
	var expired []string
	var block []string
	start := 0
	for i, line := range strings.Split(text, "\n") {
		n := i + 1
		line = strings.TrimSuffix(line, "\r")
		if block == nil {
			switch {
			case strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#"):
			case line == pemBeginCertificate:
				block, start = []string{line}, n
			default:
				return nil, nil, fmt.Errorf("%s: line %d: only CERTIFICATE blocks, blank lines and # comments are allowed", PublicRootsFile, n)
			}
			continue
		}
		if strings.HasPrefix(line, "-----BEGIN ") {
			return nil, nil, fmt.Errorf("%s: line %d: a block begins inside the block from line %d", PublicRootsFile, n, start)
		}
		block = append(block, line)
		if line != pemEndCertificate {
			continue
		}
		entry, cert, err := parsePublicRoot(strings.Join(block, "\n") + "\n")
		if err != nil {
			return nil, nil, fmt.Errorf("%s: certificate at line %d: %w", PublicRootsFile, start, err)
		}
		entries = append(entries, entry)
		if len(entries) > maxPublicRoots {
			return nil, nil, fmt.Errorf("%s: more than %d certificates", PublicRootsFile, maxPublicRoots)
		}
		if now.After(cert.NotAfter) {
			expired = append(expired, fmt.Sprintf("%s: certificate at line %d: %q expired at %s", PublicRootsFile, start, cert.Subject.String(), cert.NotAfter.UTC().Format(time.RFC3339)))
		}
		block = nil
	}
	if block != nil {
		return nil, nil, fmt.Errorf("%s: the block from line %d has no %s", PublicRootsFile, start, pemEndCertificate)
	}
	return entries, expired, nil
}

// parsePublicRoot checks one CERTIFICATE block, BEGIN to END.
func parsePublicRoot(blockText string) (*protoX509.X509Cert, *x509.Certificate, error) {
	b, rest := pem.Decode([]byte(blockText))
	if b == nil || len(rest) != 0 {
		return nil, nil, fmt.Errorf("not a PEM block")
	}
	if len(b.Headers) != 0 {
		return nil, nil, fmt.Errorf("PEM headers are not allowed")
	}
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return &protoX509.X509Cert{Base64: base64.RawURLEncoding.EncodeToString(pem.EncodeToMemory(b))}, cert, nil
}

// readPublicRoots returns PublicRootsFile's text in dir, "" when there is none.
func readPublicRoots(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, PublicRootsFile))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(data), nil
}
