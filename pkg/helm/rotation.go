// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package helm

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
)

const (
	appleKey   = "apple_signin_key_p8"
	mailboxKey = "gmail_service_account_json"
)

// ServiceSecrets maps a service's existing Secret name to the keys the init
// container consumes. The bytes are written through Kubernetes, never Helm.
type ServiceSecrets map[string]map[string][]byte

// ServiceSecretsFor selects only the enabled consumers. An absent credential
// writes an empty key so withdrawal cannot leave the old value in use.
func ServiceSecretsFor(cfg *protoOperator.Config, s *protoOperatorV1.Secrets) ServiceSecrets {
	if s == nil {
		return nil
	}
	inputs := ServiceSecrets{
		pipelineSecretName(serviceSpec{Name: "oauth"}): {appleKey: []byte(s.GetOauthAppleSigninKeyP8())},
	}
	if cfg.GetOptionalServices().GetMailbox() && cfg.GetTopology().GetMailboxNodes() > 0 {
		inputs[pipelineSecretName(serviceSpec{Name: "mailbox"})] = map[string][]byte{
			mailboxKey: []byte(s.GetMailboxGmailServiceAccountJson()),
		}
	}
	return inputs
}

// WithServiceSecrets keeps only a deterministic rollout marker per consumer.
// No credential is included in a chart file, Helm value or the kernel seed.
func (g *Generator) WithServiceSecrets(inputs ServiceSecrets) *Generator {
	c := *g
	c.secretChecksums = make(map[string]string, len(inputs))
	for name, data := range inputs {
		encoded, _ := json.Marshal(data)
		c.secretChecksums[name] = fmt.Sprintf("        checksum/secrets: \"%x\"\n", sha256.Sum256(encoded))
	}
	return &c
}
