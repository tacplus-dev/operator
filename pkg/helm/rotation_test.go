// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package helm

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"

	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
)

func TestUniConfigServiceRotation(t *testing.T) {
	cfg := everythingConfig()
	cfg.Topology.OauthNodes = 2
	render := func(apple, mail string) *Charts {
		t.Helper()
		inputs := ServiceSecretsFor(cfg, &protoOperatorV1.Secrets{OauthAppleSigninKeyP8: apple, MailboxGmailServiceAccountJson: mail})
		charts, err := New("test", "1.2", nil, nil, nil).WithServiceSecrets(inputs).Generate(cfg, 1, false)
		if err != nil {
			t.Fatal(err)
		}
		for file, data := range charts.Files {
			for _, s := range []string{apple, mail} {
				if s != "" && (bytes.Contains(data, []byte(s)) || bytes.Contains(data, []byte(base64.StdEncoding.EncodeToString([]byte(s))))) {
					t.Fatalf("%s contains service credentials", file)
				}
			}
		}
		return charts
	}
	before := render("synthetic-apple-first", "synthetic-mail-first")
	for _, tc := range []struct {
		name, apple, mail, svc string
		count                  int
	}{
		{"recreate", "synthetic-apple-first", "synthetic-mail-first", "", 0},
		{"apple", "synthetic-apple-next", "synthetic-mail-first", "oauth", 2},
		{"withdraw", "", "synthetic-mail-first", "oauth", 2},
		{"mail", "synthetic-apple-first", "synthetic-mail-next", "mailbox", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			after := render(tc.apple, tc.mail)
			changed := 0
			for name, prior := range before.Files {
				next := after.Files[name]
				if bytes.Equal(prior, next) {
					continue
				}
				if !strings.Contains(name, "/"+tc.svc+"/") || !bytes.Contains(next, []byte("checksum/secrets:")) {
					t.Errorf("unexpected change to %s", name)
				}
				changed += bytes.Count(next, []byte("checksum/secrets:"))
			}
			if changed != tc.count {
				t.Fatalf("%d pods affected, want %d", changed, tc.count)
			}
		})
	}
	if got := ServiceSecretsFor(seaTrialsConfig(), &protoOperatorV1.Secrets{}); len(got) != 1 || got["oauth-pipeline-secrets"]["apple_signin_key_p8"] == nil {
		t.Fatal("expected only the enabled service's empty key")
	}
}
