// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"gopkg.in/yaml.v3"
	"helm.sh/helm/v3/pkg/action"
	helmloader "helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/releaseutil"
	corev1 "k8s.io/api/core/v1"
	k8syaml "sigs.k8s.io/yaml"

	"github.com/tacplus-dev/operator/pkg/deployment"
	"github.com/tacplus-dev/operator/pkg/helm"
	protoOauth "github.com/tacplus-dev/operator/tacplus/types/services/oauth"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
)

// The uni-config (#17) is the one document that defines a deployment:
// operatorv1.UniConfig (proto/services/uniconfig.proto). The deployment's
// pipeline can apply it as one namespaced Secret for the in-cluster operator.
//
// The rest of the operator reads and writes a config directory. Both the
// Secret and --uni-config expand into a private directory (0700, files 0600)
// rebuilt from the document at startup.
const (
	// UniConfigSecretName is the Secret in the operator's namespace that
	// carries the deployment's uni-config, read by GET through the API only.
	UniConfigSecretName = "uni-config"
	// UniConfigSecretKey is that Secret's one key: the serialized UniConfig.
	UniConfigSecretKey = "uni-config"

	// ServiceSecretsFile holds, in an expanded uni-config, the services' own
	// secrets (everything under secrets but crypto). They reach only the
	// corresponding service Secret and never travel in Helm values.
	ServiceSecretsFile = "service-secrets.yaml"
	// uniConfigExpandedMarker marks a directory ExpandUniConfig wrote, the
	// only non-empty one it replaces.
	uniConfigExpandedMarker = ".uni-config-expanded"
	// SecretVersionsFile is the committed map of secret_versions: for each
	// secrets field, the immutable secret version its value is.
	SecretVersionsFile = "secret-versions.yaml"
)

// serviceNameRe is what a services key may be: it names a file.
var serviceNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

var secretFieldNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

// secretVersionRe is an immutable secret version: a numbered Secret Manager
// version, never an alias such as "latest" that resolves at deploy time
// (decisions/deterministic-deployments-2026-11-02.md).
var secretVersionRe = regexp.MustCompile(`^projects/[^/]+/secrets/[^/]+/versions/[1-9][0-9]*$`)

// tenantScopedFields are the keys of a deployment's uni-config that would
// carry a tenant's configuration. None has a place in it: a tenant's settings,
// sign-in and secrets are that tenant's own uni-config's (decisions/
// deterministic-deployments-2026-11-02.md, addendum "deployment and tenant
// uni-configs never mix"); a tenant reaches the deployment only as derived
// state (its record, tid and placement).
var tenantScopedFields = []string{"tenants", "tenant_configs", "tenant_secrets"}

// ParseUniConfig parses a serialized uni-config (YAML, JSON or binary proto),
// as it is applied to a cluster, and refuses one that is not a whole,
// well-formed deployment: a tenant-scoped key, an unknown or retired field (by
// its path), a missing required secret or secret version (by its name), and
// secret material in the committed part.
func ParseUniConfig(data []byte) (*protoOperatorV1.UniConfig, error) {
	return parseUniConfig(data, true)
}

// ParseUniConfigRecord parses a uni-config's record (RecordUniConfig): the same
// checks as ParseUniConfig, but it must hold no secret value, only versions.
func ParseUniConfigRecord(data []byte) (*protoOperatorV1.UniConfig, error) {
	return parseUniConfig(data, false)
}

func parseUniConfig(data []byte, applied bool) (*protoOperatorV1.UniConfig, error) {
	uc, err := decodeUniConfig(data)
	if err != nil {
		return nil, err
	}
	if err := checkUniConfig(uc, applied); err != nil {
		return nil, err
	}
	if err := protoOperatorV1.ValidateUniConfig(uc); err != nil {
		return nil, fmt.Errorf("uni-config: %w", err)
	}
	return uc, nil
}

// RecordUniConfig keeps secret versions and drops their values. It fails closed
// on service YAML without a generated redactor unless the typed config has no
// set string or bytes. An omitted service is recorded by its text's sha256 and
// prevents the record from being applied.
func RecordUniConfig(uc *protoOperatorV1.UniConfig) (*protoOperatorV1.UniConfig, error) {
	if err := checkPublicConfig(uc); err != nil {
		return nil, err
	}
	return publicUniConfig(uc)
}

// UniConfigDigest returns the sha256 of the record's deterministic binary
// encoding. A record and its applied document share a digest, including the
// sha256 of each service's raw text where the record failed closed.
func UniConfigDigest(uc *protoOperatorV1.UniConfig) (string, error) {
	record, err := RecordUniConfig(uc)
	if err != nil {
		return "", err
	}
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(record)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// RedactedUniConfig shows the record with each set secret marked REDACTED.
// Services the record omits to fail closed appear only by name and text sha256.
// A document with an omitted service cannot be applied.
func RedactedUniConfig(uc *protoOperatorV1.UniConfig) ([]byte, error) {
	public, err := RecordUniConfig(uc)
	if err != nil {
		return nil, err
	}
	public.Secrets = uc.GetSecrets()
	return protoOperatorV1.UniConfigToYAML(protoOperatorV1.RedactUniConfig(public))
}

// decodeUniConfig parses data strictly: the generated parser drops what it does
// not know, so the field names are checked against the message first.
func decodeUniConfig(data []byte) (*protoOperatorV1.UniConfig, error) {
	md := (&protoOperatorV1.UniConfig{}).ProtoReflect().Descriptor()
	var tree any
	if err := yaml.Unmarshal(data, &tree); err == nil {
		if doc, ok := tree.(map[string]any); ok {
			for _, k := range tenantScopedFields {
				if _, ok := doc[k]; ok {
					return nil, fmt.Errorf("uni-config: %s is tenant-scoped: a tenant's configuration is that tenant's own uni-config, never the deployment's", k)
				}
			}
			if unknown := unknownFields(md, doc, ""); len(unknown) > 0 {
				return nil, fmt.Errorf("uni-config: unknown field(s): %s", strings.Join(unknown, ", "))
			}
			uc, err := protoOperatorV1.UniConfigFromBytes(data)
			if err != nil {
				return nil, fmt.Errorf("uni-config: %w", err)
			}
			return uc, nil
		}
	}
	uc := &protoOperatorV1.UniConfig{}
	if err := proto.Unmarshal(data, uc); err != nil {
		return nil, fmt.Errorf("uni-config: neither YAML, JSON nor a binary UniConfig: %w", err)
	}
	if unknown := unknownBinaryFields(uc.ProtoReflect(), ""); len(unknown) > 0 {
		return nil, fmt.Errorf("uni-config: unknown field(s): %s", strings.Join(unknown, ", "))
	}
	return uc, nil
}

// unknownFields returns the path of every key in node that md does not
// declare, by its proto or its JSON name. A retired (reserved) name is unknown
// too, and says so.
func unknownFields(md protoreflect.MessageDescriptor, node any, at string) []string {
	// These well-known types use arbitrary JSON keys in their YAML form.
	switch md.FullName() {
	case "google.protobuf.Struct", "google.protobuf.Value", "google.protobuf.ListValue":
		return nil
	}
	m, ok := node.(map[string]any)
	if !ok {
		return nil
	}
	var out []string
	for _, k := range sortedKeys(m) {
		p := joinFieldPath(at, k)
		fd := md.Fields().ByName(protoreflect.Name(k))
		if fd == nil {
			fd = md.Fields().ByJSONName(k)
		}
		if fd == nil {
			if (at == "secrets" || strings.HasPrefix(at, "secrets.")) && !secretFieldNameRe.MatchString(k) {
				out = append(out, "secrets.<unnamed key>")
				continue
			}
			reserved := md.ReservedNames()
			for i := 0; i < reserved.Len(); i++ {
				name := string(reserved.Get(i))
				if k == name || k == jsonName(name) {
					p += " (retired)"
					break
				}
			}
			out = append(out, p)
			continue
		}
		v := m[k]
		switch {
		case fd.IsMap():
			if fd.MapValue().Message() == nil {
				continue
			}
			if entries, ok := v.(map[string]any); ok {
				for _, ek := range sortedKeys(entries) {
					out = append(out, unknownFields(fd.MapValue().Message(), entries[ek], p+"."+ek)...)
				}
			}
		case fd.Message() == nil:
		case fd.IsList():
			if items, ok := v.([]any); ok {
				for i, item := range items {
					out = append(out, unknownFields(fd.Message(), item, fmt.Sprintf("%s[%d]", p, i))...)
				}
			}
		default:
			out = append(out, unknownFields(fd.Message(), v, p)...)
		}
	}
	return out
}

// kernel.yaml is the operator's editable KernelSourceConfig, whose fields
// differ from the generated kernel.Config that pods receive.
func unknownKernelFields(t reflect.Type, node any, at string) []string {
	var out []string
	switch t.Kind() {
	case reflect.Pointer:
		return unknownKernelFields(t.Elem(), node, at)
	case reflect.Slice:
		items, _ := node.([]any)
		for i, item := range items {
			out = append(out, unknownKernelFields(t.Elem(), item, fmt.Sprintf("%s[%d]", at, i))...)
		}
	case reflect.Struct:
		fields := make(map[string]reflect.Type, t.NumField())
		for f := range t.Fields() {
			name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			fields[name] = f.Type
		}
		m, _ := node.(map[string]any)
		for _, key := range sortedKeys(m) {
			p := joinFieldPath(at, key)
			if field := fields[key]; field != nil {
				out = append(out, unknownKernelFields(field, m[key], p)...)
			} else {
				out = append(out, p)
			}
		}
	}
	return out
}

// jsonName is a proto field name's JSON name: secret_versions, secretVersions.
func jsonName(name string) string {
	parts := strings.Split(name, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

// unknownBinaryFields is unknownFields for a binary message: the field numbers
// it carried that its descriptor does not declare.
func unknownBinaryFields(m protoreflect.Message, at string) []string {
	var out []string
	for raw := m.GetUnknown(); len(raw) > 0; {
		number, _, size := protowire.ConsumeField(raw)
		if size < 0 {
			return append(out, joinFieldPath(at, "<invalid field>"))
		}
		p := joinFieldPath(at, fmt.Sprintf("#%d", number))
		if m.Descriptor().ReservedRanges().Has(number) {
			p += " (retired)"
		}
		out = append(out, p)
		raw = raw[size:]
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		p := joinFieldPath(at, string(fd.Name()))
		switch {
		case fd.IsMap():
			if fd.MapValue().Message() != nil {
				v.Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
					out = append(out, unknownBinaryFields(mv.Message(), p+"."+k.String())...)
					return true
				})
			}
		case fd.Message() == nil:
		case fd.IsList():
			for i := 0; i < v.List().Len(); i++ {
				out = append(out, unknownBinaryFields(v.List().Get(i).Message(), fmt.Sprintf("%s[%d]", p, i))...)
			}
		default:
			out = append(out, unknownBinaryFields(v.Message(), p)...)
		}
		return true
	})
	return out
}

func joinFieldPath(at, name string) string {
	if at == "" {
		return name
	}
	return at + "." + name
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Inspect the original YAML before a typed parser can discard an unknown field
// or a YAML merge can hide an overridden value. Errors name fields, never values.
func inspectPublicYAML(text, at string) error {
	decoder := yaml.NewDecoder(strings.NewReader(text))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err == io.EOF {
		return nil
	} else if err != nil {
		return fmt.Errorf("uni-config: %s: invalid YAML", at)
	}
	if err := inspectPublicNode(doc.Content[0], at); err != nil {
		return err
	}
	if err := decoder.Decode(&doc); err != io.EOF {
		return fmt.Errorf("uni-config: %s: expected a single YAML document", at)
	}
	return nil
}

func inspectPublicNode(n *yaml.Node, at string) error {
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i < len(n.Content); i += 2 {
			key, value := n.Content[i], n.Content[i+1]
			var name string
			if err := key.Decode(&name); err != nil {
				return fmt.Errorf("uni-config: %s: invalid mapping key", at)
			}
			p := joinFieldPath(at, name)
			if p == "operator.pki" && value.ShortTag() != "!!null" {
				return fmt.Errorf("uni-config: %s is secret material: it belongs in secrets.crypto", p)
			}
			if name == "client_secret" || name == "clientSecret" ||
				p == "operator.llm_credential" || p == "operator.llmCredential" ||
				p == "operator.gitlab_registry_token" || p == "operator.gitlabRegistryToken" {
				v := value
				if v.Kind == yaml.AliasNode {
					v = v.Alias
				}
				if v.ShortTag() != "!!null" && (v.Value != "" || len(v.Content) > 0) {
					return fmt.Errorf("uni-config: %s is secret material", p)
				}
			}
			if err := inspectPublicNode(value, p); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, item := range n.Content {
			if err := inspectPublicNode(item, fmt.Sprintf("%s[%d]", at, i)); err != nil {
				return err
			}
		}
	}
	// Alias targets are visited at their definition in this document.
	return nil
}

// UniConfigOperator parses the uni-config's operator part, operator.yaml's
// text, as the operator Config, refusing an unknown or retired key by its path
// (operator.topology.kmaker_nodes) as it would in a typed field.
func UniConfigOperator(uc *protoOperatorV1.UniConfig) (*protoOperator.Config, error) {
	text := uc.GetOperator()
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("uni-config: operator is required")
	}
	if err := inspectPublicYAML(text, "operator"); err != nil {
		return nil, err
	}
	var tree map[string]any
	if err := yaml.Unmarshal([]byte(text), &tree); err != nil {
		return nil, fmt.Errorf("uni-config: operator: invalid YAML mapping")
	}
	md := (&protoOperator.Config{}).ProtoReflect().Descriptor()
	if unknown := unknownFields(md, tree, "operator"); len(unknown) > 0 {
		return nil, fmt.Errorf("uni-config: unknown field(s): %s", strings.Join(unknown, ", "))
	}
	op, err := protoOperator.ConfigFromBytes([]byte(text))
	if err != nil {
		return nil, fmt.Errorf("uni-config: operator: a value does not have its field's type in operator's Config")
	}
	return op, nil
}

// checkPublicConfig also protects callers which construct a UniConfig directly.
func checkPublicConfig(uc *protoOperatorV1.UniConfig) error {
	op, err := UniConfigOperator(uc)
	if err != nil {
		return err
	}
	// The fleet's operator.yaml sets tenants/tenant_ids. Commit ee60476 uses
	// them when kernel refuses access to its records. Keep accepting them
	// pending Jody's Q2 on tacplus-dev/operator#17 (until kernel#69).
	if err := checkOperatorSecrets(op, "operator"); err != nil {
		return err
	}
	for _, name := range sortedKeys(uc.GetServices()) {
		if err := inspectPublicYAML(uc.Services[name], "services."+name); err != nil {
			return err
		}
	}
	if text, ok := uc.GetServices()["operator"]; ok && !isOmittedServiceConfig("operator", text) {
		holder, err := parseServiceConfig(serviceConfigField("operator"), text)
		if err != nil {
			return err
		}
		if err := checkOperatorSecrets(holder.GetOperatorConfig(), "services.operator"); err != nil {
			return err
		}
	}
	if text, ok := uc.GetServices()["oauth"]; ok {
		if config, err := protoOauth.ConfigFromBytes([]byte(text)); err == nil {
			for i, provider := range config.GetProviders() {
				if provider.GetClientSecret() != "" {
					return fmt.Errorf("uni-config: services.oauth.providers[%d].client_secret is secret material", i)
				}
			}
		}
	}

	return nil
}

// checkOperatorSecrets refuses secret material in either public operator config.
func checkOperatorSecrets(op *protoOperator.Config, at string) error {
	if op.GetPki() != nil {
		return fmt.Errorf("uni-config: %s.pki is secret material: it belongs in secrets.crypto", at)
	}
	if op.GetLlmCredential() != "" {
		return fmt.Errorf("uni-config: %s.llm_credential is secret material: it belongs in secrets.crypto", at)
	}
	if op.GetGitlabRegistryToken() != "" {
		return fmt.Errorf("uni-config: %s.gitlab_registry_token is secret material: it belongs in secrets.crypto", at)
	}
	for i, provider := range op.GetClusterOauth().GetProviders() {
		if provider.GetClientSecret() != "" {
			return fmt.Errorf("uni-config: %s.cluster_oauth.providers[%d].client_secret is secret material", at, i)
		}
	}
	if op.GetTls() != nil && !proto.Equal(op.Tls, protoOperator.RedactTLSConfig(op.Tls)) {
		return fmt.Errorf("uni-config: %s.tls is secret material: it belongs in secrets.crypto", at)
	}
	if !proto.Equal(op, protoOperator.RedactConfig(op)) {
		return fmt.Errorf("uni-config: %s holds secret material (a value the generated operator.RedactConfig redacts): it belongs in secrets.crypto", at)
	}
	return nil
}

// checkUniConfig refuses a uni-config with a required part missing, secret
// material outside secrets, a secret a configured feature needs without its
// value (applied), a secret version that is not immutable, or a services key
// that cannot name a file. secret_versions is optional: omitted or empty, no
// version is asked for; supplied, it must be complete, naming every secret a
// configured feature needs and every value that is set. A record (applied
// false) holds no secret value at all.
func checkUniConfig(uc *protoOperatorV1.UniConfig, applied bool) error {
	if err := checkPublicConfig(uc); err != nil {
		return err
	}
	if _, _, err := parsePublicRoots(uc.GetPublicRootCerts(), time.Now()); err != nil {
		return fmt.Errorf("uni-config: public_root_certs: %w", err)
	}

	var providers *protoOauth.Config
	for _, name := range sortedKeys(uc.GetServices()) {
		if !serviceNameRe.MatchString(name) {
			return fmt.Errorf("uni-config: services key %q is not a service name", name)
		}
		p := "services." + name
		raw := uc.Services[name]
		if applied && strings.HasPrefix(raw, uniConfigOmittedPrefix) {
			return fmt.Errorf("uni-config: %s was omitted from a record or view (fail closed) and cannot be applied", p)
		}
		if isOmittedServiceConfig(name, raw) {
			continue
		}
		var tree map[string]any
		if err := yaml.Unmarshal([]byte(raw), &tree); err != nil {
			return fmt.Errorf("uni-config: %s: invalid YAML mapping", p)
		}
		fd := serviceConfigField(name)
		var unknown []string
		if name == "kernel" {
			unknown = unknownKernelFields(reflect.TypeFor[KernelSourceConfig](), tree, p)
		} else if fd != nil {
			unknown = unknownFields(fd.Message(), tree, p)
		}
		if len(unknown) > 0 {
			return fmt.Errorf("uni-config: unknown field(s): %s", strings.Join(unknown, ", "))
		}
		if name == "kernel" {
			if err := checkKernelInstallation(tree); err != nil {
				return fmt.Errorf("uni-config: %w", err)
			}
			var kernel KernelSourceConfig
			if err := yaml.Unmarshal([]byte(raw), &kernel); err != nil {
				return fmt.Errorf("uni-config: %s: a value does not have its field's type", p)
			}
		} else if fd != nil {
			holder, err := parseServiceConfig(fd, raw)
			if err != nil {
				return err
			}
			if gw := holder.GetGatewayConfig(); applied && (gw.GetExternalKeyPemRedacted() || strings.TrimSpace(gw.GetExternalKeyPem()) == "REDACTED") {
				return fmt.Errorf("uni-config: services.gateway.external_key_pem was redacted and cannot be applied")
			}
			if name == "oauth" {
				providers = holder.GetOauthConfig()
			}
		}
	}
	for _, p := range sortedKeys(uc.GetOpaPolicies()) {
		if _, err := opaPolicyPath(p); err != nil {
			return err
		}
	}

	secretsMD := (&protoOperatorV1.Secrets{}).ProtoReflect().Descriptor()
	versions := uc.GetSecretVersions()
	for _, field := range sortedKeys(versions) {
		if secretsMD.Fields().ByName(protoreflect.Name(field)) == nil {
			return fmt.Errorf("uni-config: secret_versions.%s names no field of secrets", field)
		}
		if !secretVersionRe.MatchString(versions[field]) {
			return fmt.Errorf("uni-config: secret_versions.%s is not an immutable secret version: want projects/<project>/secrets/<secret>/versions/<n>", field)
		}
	}

	// Which secrets the deployment needs: crypto always, a service's when the
	// config that uses it is set.
	required := []struct{ field, why string }{{"crypto", "the deployment's PKI"}}
	for i, p := range providers.GetProviders() {
		if p.GetApple() != nil {
			required = append(required, struct{ field, why string }{"oauth_apple_signin_key_p8", fmt.Sprintf("services.oauth.providers[%d] is a Sign in with Apple provider", i)})
		} else if needsProviderSecret(p) {
			required = append(required, struct{ field, why string }{"oauth_provider_client_secrets", fmt.Sprintf("services.oauth.providers[%d] uses client secret authentication", i)})
		}
	}
	if text, ok := uc.GetServices()["mailbox"]; ok {
		var mailbox map[string]any
		if err := yaml.Unmarshal([]byte(text), &mailbox); err != nil {
			return fmt.Errorf("uni-config: services.mailbox: invalid YAML mapping")
		}
		if mailbox["gmail"] != nil {
			required = append(required, struct{ field, why string }{"mailbox_gmail_service_account_json", "mailbox's gmail is set"})
		}
	}
	// Source metadata belongs to the assembling pipeline. Preserve completeness
	// checks for documents that include the legacy version map.
	for _, r := range required {
		if len(versions) != 0 && versions[r.field] == "" {
			return fmt.Errorf("uni-config: secret_versions.%s is required: %s", r.field, r.why)
		}
	}

	set := map[string]bool{}
	uc.GetSecrets().ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		set[string(fd.Name())] = true
		return true
	})
	if !applied {
		if len(set) > 0 {
			return fmt.Errorf("uni-config: a record holds no secret value, only secret_versions: secrets.%s is set", strings.Join(sortedKeys(set), ", secrets."))
		}
		return nil
	}
	for _, r := range required {
		if !set[r.field] {
			return fmt.Errorf("uni-config: secrets.%s is required: %s", r.field, r.why)
		}
	}
	for _, field := range sortedKeys(set) {
		if len(versions) != 0 && versions[field] == "" {
			return fmt.Errorf("uni-config: secrets.%s has no version in secret_versions: a value no record can name is not reproducible", field)
		}
	}
	if err := bindProviderSecrets(providers, uc.GetSecrets()); err != nil {
		return err
	}
	crypto, err := protoOperator.ConfigFromBytes([]byte(uc.GetSecrets().GetCrypto()))
	if err != nil {
		return fmt.Errorf("uni-config: secrets.crypto is not a crypto.yaml")
	}
	if len(crypto.GetPki().GetRootCa().GetChain()) == 0 {
		return fmt.Errorf("uni-config: secrets.crypto: pki.root_ca is required")
	}
	return nil
}

func needsProviderSecret(p *protoOauth.ProviderConfig) bool {
	return p.GetEnable() && p.GetApple() == nil && p.GetClientAuth() != protoOauth.ClientAuth_CLIENT_AUTH_FEDERATED
}

// bindProviderSecrets joins only the fleet OAuth provider list and its private
// inputs. Neither tenant configuration nor the public service YAML is changed.
func bindProviderSecrets(cfg *protoOauth.Config, secrets *protoOperatorV1.Secrets) error {
	entries := secrets.GetOauthProviderClientSecrets()
	seen := make(map[string]bool)
	used := 0
	for i, p := range cfg.GetProviders() {
		name := p.GetName()
		if name == "" || seen[name] {
			return fmt.Errorf("uni-config: services.oauth.providers[%d].name must be present and unique", i)
		}
		seen[name] = true
		if !needsProviderSecret(p) {
			continue
		}
		credential := entries[name]
		if credential.GetClientSecret() == "" {
			return fmt.Errorf("uni-config: secrets.oauth_provider_client_secrets missing entry for services.oauth.providers[%d]", i)
		}
		p.ClientSecret = credential.GetClientSecret()
		used++
	}
	if used != len(entries) {
		return fmt.Errorf("uni-config: secrets.oauth_provider_client_secrets contains an unused entry")
	}
	return nil
}

// opaPolicyPath returns where an opa_policies key goes under services/opa/,
// refusing one that would leave that directory.
func opaPolicyPath(key string) (string, error) {
	clean := path.Clean(key)
	if key == "" || path.IsAbs(key) || clean != key || clean == "." || strings.HasPrefix(clean, "../") || clean == ".." {
		return "", fmt.Errorf("uni-config: opa_policies key %q is not a relative path under services/opa/", key)
	}
	return filepath.FromSlash(clean), nil
}

// AssembleUniConfig reads a config directory, as a deployment commits it
// (operator.yaml, images.yaml, services/, secret-versions.yaml, and
// public-roots.pem if present) plus, if present, its crypto.yaml and
// service-secrets.yaml, into a uni-config.
// deploy.list, a local development filter, is not part of it, and a tenant's
// configuration (tenants/<name>/) is refused: it is that tenant's own
// uni-config's.
func AssembleUniConfig(dir string) (*protoOperatorV1.UniConfig, error) {
	cfg, err := LoadConfig(dir)
	if err != nil {
		return nil, err
	}
	op := proto.Clone(cfg).(*protoOperator.Config)
	op.Pki = nil
	op.LlmCredential = ""
	op.GitlabRegistryToken = ""

	opText, err := protoOperator.ConfigToYAML(op)
	if err != nil {
		return nil, fmt.Errorf("marshaling the operator Config: %w", err)
	}

	secrets, err := LoadServiceSecrets(dir)
	if err != nil {
		return nil, err
	}
	if secrets == nil {
		secrets = &protoOperatorV1.Secrets{}
	}
	// secrets.crypto is crypto.yaml's shape holding every secret of the
	// operator's Config, wherever the dir kept it (operator.yaml may hold the
	// registry token).
	if cfg.GetPki() != nil || cfg.GetLlmCredential() != "" || cfg.GetGitlabRegistryToken() != "" {
		crypto, err := protoOperator.ConfigToYAML(&protoOperator.Config{
			Pki:                 cfg.GetPki(),
			LlmCredential:       cfg.GetLlmCredential(),
			GitlabRegistryToken: cfg.GetGitlabRegistryToken(),
		})
		if err != nil {
			return nil, fmt.Errorf("marshaling %s: %w", OperatorCryptoFile, err)
		}
		secrets.Crypto = string(crypto)
	}
	versions, err := loadSecretVersions(dir)
	if err != nil {
		return nil, err
	}

	// The fleet's public roots: assemble is where a malformed set stops the
	// pipeline. An expired root does not: uni-config assemble warns of it.
	publicRoots, err := readPublicRoots(dir)
	if err != nil {
		return nil, err
	}
	if _, _, err := parsePublicRoots(publicRoots, time.Now()); err != nil {
		return nil, err
	}

	uc := &protoOperatorV1.UniConfig{
		Operator:        string(opText),
		Services:        map[string]string{},
		OpaPolicies:     map[string]string{},
		Secrets:         secrets,
		SecretVersions:  versions,
		PublicRootCerts: publicRoots,
	}

	servicesDir := filepath.Join(dir, "services")
	entries, err := os.ReadDir(servicesDir)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("reading services/: %w", err)
	}
	for _, e := range entries {
		name, isYAML := strings.CutSuffix(e.Name(), ".yaml")
		if e.IsDir() || !isYAML {
			continue
		}
		data, err := os.ReadFile(filepath.Join(servicesDir, e.Name()))
		if err != nil {
			return nil, err
		}
		uc.Services[name] = string(data)
	}

	opaDir := OPAPolicyDir(dir)
	err = filepath.WalkDir(opaDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		// macOS metadata, never policy: opa hands every file under its
		// directory to the rego parser, and an AppleDouble ._main.rego took
		// opa0 down on 2026-09-04.
		if strings.HasPrefix(d.Name(), "._") || d.Name() == ".DS_Store" {
			return nil
		}
		rel, err := filepath.Rel(opaDir, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		uc.OpaPolicies[filepath.ToSlash(rel)] = string(data)
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("reading services/opa/: %w", err)
	}

	if entries, err := os.ReadDir(filepath.Join(dir, "tenants")); err == nil {
		where := "tenants/"
		if len(entries) != 0 {
			where += entries[0].Name()
		}
		return nil, fmt.Errorf("%s: tenant configuration belongs in the tenant's own uni-config", where)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("reading tenants/: %w", err)
	}
	if err := checkPublicConfig(uc); err != nil {
		return nil, err
	}
	return uc, nil
}

// loadSecretVersions reads secret-versions.yaml, the committed map of
// secret_versions. A directory without it names no version.
func loadSecretVersions(dir string) (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(dir, SecretVersionsFile))
	if os.IsNotExist(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", SecretVersionsFile, err)
	}
	versions := map[string]string{}
	if err := yaml.Unmarshal(data, &versions); err != nil {
		return nil, fmt.Errorf("parsing %s: want a map of secrets field to secret version: %w", SecretVersionsFile, err)
	}
	return versions, nil
}

func removePreviousExpansion(dir string, removeAll func(string) error) error {
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		// A directory this expanded before (the in-cluster operator's
		// working directory, which outlives its container's restart on a new
		// uni-config) is replaced whole; any other is refused.
		markerPath := filepath.Join(dir, uniConfigExpandedMarker)
		marker, err := os.Lstat(markerPath)
		if err != nil || !marker.Mode().IsRegular() || marker.Size() != 0 {
			return fmt.Errorf("expanding the uni-config: %s is not empty", dir)
		}
		for _, e := range entries {
			// An interrupted cleanup must still be recognizable on the next start.
			if e.Name() == uniConfigExpandedMarker {
				continue
			}
			if err := removeAll(filepath.Join(dir, e.Name())); err != nil {
				return fmt.Errorf("expanding the uni-config: %w", err)
			}
		}
		if err := removeAll(markerPath); err != nil {
			return fmt.Errorf("expanding the uni-config: %w", err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ExpandUniConfig writes a parsed uni-config into dir as the config directory
// the rest of the operator reads. dir must not exist yet, be empty, or be one
// ExpandUniConfig wrote, which it replaces whole: two deployments' files, or
// two uni-configs', must never mix. The secret files are readable by their
// owner only.
func ExpandUniConfig(uc *protoOperatorV1.UniConfig, dir string) error {
	if err := removePreviousExpansion(dir, os.RemoveAll); err != nil {
		return err
	}
	if err := makeExpansionDir(dir); err != nil {
		return fmt.Errorf("expanding the uni-config: %w", err)
	}
	if err := os.Chmod(dir, configDirMode); err != nil {
		return err
	}
	if err := writeConfigFile(filepath.Join(dir, uniConfigExpandedMarker), nil); err != nil {
		return err
	}

	op, err := UniConfigOperator(uc)
	if err != nil {
		return err
	}
	s := uc.GetSecrets()
	if err := SaveSettings(dir, op); err != nil {
		return err
	}
	if s.GetCrypto() != "" {
		// crypto.yaml also names the services the LLM credential fans out to,
		// which SaveSettings keeps out of operator.yaml.
		crypto, err := protoOperator.ConfigFromBytes([]byte(s.GetCrypto()))
		if err != nil {
			return fmt.Errorf("uni-config: secrets.crypto is not a crypto.yaml")
		}
		crypto.LlmCredentialServices = dedupe(append(crypto.LlmCredentialServices, op.GetLlmCredentialServices()...))
		if err := writeConfigYAML(filepath.Join(dir, OperatorCryptoFile), crypto); err != nil {
			return err
		}
	}
	if len(op.GetImageDigests()) > 0 {
		if err := writeConfigYAML(filepath.Join(dir, OperatorImagesFile), &protoOperator.Config{ImageDigests: op.GetImageDigests()}); err != nil {
			return err
		}
	}

	versions, err := yaml.Marshal(uc.GetSecretVersions())
	if err != nil {
		return err
	}
	if err := writeConfigFile(filepath.Join(dir, SecretVersionsFile), versions); err != nil {
		return err
	}
	data, err := protoOperatorV1.SecretsToYAML(serviceSecretsOf(s))
	if err != nil {
		return fmt.Errorf("marshaling %s: %w", ServiceSecretsFile, err)
	}
	if err := writeConfigFile(filepath.Join(dir, ServiceSecretsFile), data); err != nil {
		return err
	}
	if uc.GetPublicRootCerts() != "" {
		if err := writeConfigFile(filepath.Join(dir, PublicRootsFile), []byte(uc.GetPublicRootCerts())); err != nil {
			return err
		}
	}

	for name, text := range uc.GetServices() {
		if !serviceNameRe.MatchString(name) {
			return fmt.Errorf("uni-config: services key %q is not a service name", name)
		}
		if err := writeFileAll(filepath.Join(dir, "services", name+".yaml"), []byte(text)); err != nil {
			return err
		}
	}
	for key, text := range uc.GetOpaPolicies() {
		rel, err := opaPolicyPath(key)
		if err != nil {
			return err
		}
		if err := writeFileAll(filepath.Join(OPAPolicyDir(dir), rel), []byte(text)); err != nil {
			return err
		}
	}
	return nil
}

func writeConfigYAML(p string, cfg *protoOperator.Config) error {
	data, err := protoOperator.ConfigToYAML(cfg)
	if err != nil {
		return fmt.Errorf("marshaling %s: %w", filepath.Base(p), err)
	}
	return writeConfigFile(p, data)
}

// Set the owner bits before descending into each new directory, even when
// the process umask masks one of them. Leave existing parent directories alone.
func makeExpansionDir(dir string) error {
	err := os.Mkdir(dir, configDirMode)
	if os.IsNotExist(err) {
		if err := makeExpansionDir(filepath.Dir(dir)); err != nil {
			return err
		}
		err = os.Mkdir(dir, configDirMode)
	}
	if os.IsExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.Chmod(dir, configDirMode)
}

func writeFileAll(p string, data []byte) error {
	if err := makeExpansionDir(filepath.Dir(p)); err != nil {
		return err
	}
	return writeConfigFile(p, data)
}

// Only the UniConfig path owns service Secret writes. A legacy directory
// may contain assembly inputs, but it does not opt in to operator writes.
func expandedServiceSecrets(dir string, cfg *protoOperator.Config) (helm.ServiceSecrets, error) {
	if _, err := os.Stat(filepath.Join(dir, uniConfigExpandedMarker)); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	s, err := LoadServiceSecrets(dir)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, fmt.Errorf("expanded uni-config missing %s", ServiceSecretsFile)
	}
	return helm.ServiceSecretsFor(cfg, s), nil
}

// LoadServiceSecrets reads the services' own Secrets messages from an expanded
// uni-config. A directory without the file uses pipeline-owned Secrets.
func LoadServiceSecrets(dir string) (*protoOperatorV1.Secrets, error) {
	data, err := os.ReadFile(filepath.Join(dir, ServiceSecretsFile))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", ServiceSecretsFile, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 || strings.TrimSpace(string(data)) == "{}" {
		return &protoOperatorV1.Secrets{}, nil
	}
	s, err := protoOperatorV1.SecretsFromBytes(data)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", ServiceSecretsFile, err)
	}
	return serviceSecretsOf(s), nil
}

// serviceSecretsOf is the part of s that services' pods read: everything but
// crypto, which only the operator does.
func serviceSecretsOf(s *protoOperatorV1.Secrets) *protoOperatorV1.Secrets {
	return &protoOperatorV1.Secrets{
		OauthAppleSigninKeyP8:          s.GetOauthAppleSigninKeyP8(),
		OauthProviderClientSecrets:     s.GetOauthProviderClientSecrets(),
		MailboxGmailServiceAccountJson: s.GetMailboxGmailServiceAccountJson(),
	}
}

// ValidateUniConfig is what the pipeline's diff stage runs before apply: the
// document parses (ParseUniConfig), and the deployment it defines builds the
// way generate builds it, each service's config checked against that
// service's Config, with every image it deploys pinned by digest.
func ValidateUniConfig(data []byte) error {
	return validateUniConfigStartup(data, true)
}

// Local startup validates the expanded operator config without requiring pinned images.
func validateUniConfigStartup(data []byte, inPod bool) error {
	return validateUniConfigForInstallation(data, inPod, nil)
}

func validateUniConfigForInstallation(data []byte, inPod bool, want *kernelReceipt) error {
	return stageUniConfig(data, inPod, want, nil)
}

// want is the fresh installer's expected binding. Ordinary startup passes
// nil even for a bound legacy document. Only freshFleetRender sets the
// namespace owner, after the full chart has supplied the tenant workloads.
func stageUniConfig(data []byte, inPod bool, want *kernelReceipt, out *freshRelease) error {
	uc, err := ParseUniConfig(data)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "uni-config-validate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	dir := filepath.Join(tmp, "config")
	if err := ExpandUniConfig(uc, dir); err != nil {
		return err
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		return err
	}
	if err := ValidateConfig(cfg); err != nil {
		return fmt.Errorf("uni-config: operator: %w", err)
	}
	if want != nil && (!inPod || cfg.GetDeployment() == "" || cfg.GetMode() == protoOperator.OperatorMode_GENERATE_ONLY ||
		deployment.PlatformNamespace(cfg) != want.namespace) {
		return fmt.Errorf("uni-config: kernel deployment mismatch")
	}
	if !inPod {
		return nil
	}
	if err := EnsureServiceDelegates(dir, cfg); err != nil {
		return fmt.Errorf("uni-config: %w", err)
	}
	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		return fmt.Errorf("uni-config: %w", err)
	}
	if want != nil {
		binding := dc.Kernel.GetInstallation()
		if strings.TrimSpace(want.cluster) == "" || dc.Kernel.GetClusterId() != want.cluster ||
			binding.GetInstallationId() != want.installation || binding.GetVolumeId() != want.volumeUID {
			return fmt.Errorf("uni-config: kernel installation mismatch")
		}
	}
	g, err := newGenerator()
	if err != nil {
		return err
	}
	inputs := helm.ServiceSecretsFor(cfg, uc.GetSecrets())
	g = g.WithKernelConfig(dc.Kernel).WithServiceSecrets(inputs)
	if want != nil {
		g = g.ForFreshHandoff()
	}
	charts, err := g.Generate(cfg, 0, false)
	if err != nil {
		return fmt.Errorf("uni-config: %w", err)
	}
	manifest, err := renderPinnedChart(charts, deployment.PlatformNamespace(cfg), ServiceConfigValues(dc))
	if err != nil {
		return err
	}
	if want == nil {
		return nil
	}
	charts, values, err := freshFleetRender(g, dc, *want, manifest)
	if err != nil {
		return err
	}
	if _, err := renderPinnedChart(charts, want.namespace, values); err != nil {
		return err
	}
	if out != nil {
		*out = freshRelease{charts: charts, values: values, secrets: inputs}
	}
	return nil
}

// ValidateUniConfigRecord checks a record: it parses (ParseUniConfigRecord),
// holding secret versions and no secret value. Whether the deployment it
// defines builds is ValidateUniConfig's, on the document applied with those
// versions' values.
func ValidateUniConfigRecord(data []byte) error {
	_, err := ParseUniConfigRecord(data)
	return err
}

var pinnedImage = regexp.MustCompile(`^[^@[:space:]]+@sha256:[0-9a-f]{64}$`)

func renderPinnedChart(charts *helm.Charts, namespace string, values map[string]any) (string, error) {
	files := make([]*helmloader.BufferedFile, 0, len(charts.Files))
	for name, data := range charts.Files {
		files = append(files, &helmloader.BufferedFile{Name: name, Data: data})
	}
	ch, err := helmloader.LoadFiles(files)
	if err != nil {
		return "", err
	}
	install := action.NewInstall(new(action.Configuration))
	install.ReleaseName = "schematic"
	install.Namespace = namespace
	install.ClientOnly = true
	install.DryRun = true
	rel, err := install.Run(ch, values)
	if err != nil {
		return "", fmt.Errorf("uni-config: rendering chart: %w", err)
	}
	unpinned, err := unpinnedImages(rel.Manifest)
	if err != nil {
		return "", err
	}
	if len(unpinned) > 0 {
		return "", fmt.Errorf("uni-config: images must be pinned by digest: %s", strings.Join(unpinned, ", "))
	}
	return rel.Manifest, nil
}

// Inspect the Pod templates Helm actually renders, including init containers.
// A helper definition or unused value alone does not deploy an image.
func unpinnedImages(rendered string) ([]string, error) {
	seen := map[string]bool{}
	for _, manifest := range releaseutil.SplitManifests(rendered) {
		// The generator emits workloads as Deployments and StatefulSets.
		var workload struct {
			Spec struct{ Template corev1.PodTemplateSpec }
		}
		if err := k8syaml.Unmarshal([]byte(manifest), &workload); err != nil {
			return nil, fmt.Errorf("uni-config: reading rendered pod template: %w", err)
		}
		pod := workload.Spec.Template.Spec
		for _, container := range append(pod.InitContainers, pod.Containers...) {
			if !pinnedImage.MatchString(container.Image) {
				seen[container.Image] = true
			}
		}
	}
	return sortedKeys(seen), nil
}

// readUniConfigSource reads a uni-config from a file, or from stdin for "-",
// so the pipeline can hand it over without writing it anywhere.
func readUniConfigSource(src string, stdin io.Reader) ([]byte, error) {
	if src == "-" {
		return io.ReadAll(stdin)
	}
	return os.ReadFile(src)
}

// newGenerator uses the same registry services as the generate command.
func newGenerator() (*helm.Generator, error) {
	tenantOwned, err := TenantOwnedServices()
	if err != nil {
		return nil, fmt.Errorf("reading tenant-owned services from registry: %w", err)
	}
	pinnedTenant, err := PinnedTenantServices()
	if err != nil {
		return nil, fmt.Errorf("reading pinned-tenant services from registry: %w", err)
	}
	return helm.New(CurrentSeries(), CurrentMajorMinor(), nil, tenantOwned, pinnedTenant), nil
}
