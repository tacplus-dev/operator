// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"slices"
	"testing"

	operator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

func TestOperatorCredentialRedaction(t *testing.T) {
	cfg := &operator.Config{
		GitlabRegistryToken:   "registry-sentinel",
		LlmCredential:         "provider-sentinel",
		LlmCredentialServices: []string{"example"},
	}
	view := operator.RedactConfig(cfg)
	if view.GetGitlabRegistryToken() != "REDACTED" || view.GetLlmCredential() != "REDACTED" {
		t.Fatal("operator credential visible in redacted view")
	}
	if !slices.Equal(view.GetLlmCredentialServices(), []string{"example"}) {
		t.Fatal("service names missing from redacted view")
	}
	if cfg.GetGitlabRegistryToken() != "registry-sentinel" || cfg.GetLlmCredential() != "provider-sentinel" {
		t.Fatal("redaction changed the live config")
	}
}
