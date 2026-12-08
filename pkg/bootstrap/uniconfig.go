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
	"regexp"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"gopkg.in/yaml.v3"

	"github.com/tacplus-dev/operator/pkg/helm"
	protoMailbox "github.com/tacplus-dev/operator/tacplus/types/services/mailbox"
	protoOauth "github.com/tacplus-dev/operator/tacplus/types/services/oauth"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
)

// The uni-config (#17) is the one document that defines a deployment:
// operatorv1.UniConfig (proto/services/uniconfig.proto). The deployment's
// pipeline assembles it in memory and applies it as one namespaced Secret; the
// operator reads only that.
//
// The rest of the operator works from a config directory (operator.yaml,
// crypto.yaml, services/), and writes into it as it generates
// (configs/, the kernel delegates), so the operator expands the uni-config into
// a directory of its own, private to the process, and works from there. That
// directory is the operator's working state, not a second source: it is
// rebuilt from the uni-config at every start.
const (
	// UniConfigSecretName is the namespaced Secret that carries the uni-config.
	UniConfigSecretName = "uni-config"
	// UniConfigSecretKey is that Secret's single key: the serialized UniConfig.
	UniConfigSecretKey = "uni-config"
	// ServiceSecretsFile holds, in an expanded uni-config, the services' own
	// secrets (secrets.oauth_apple_signin_key_p8,
	// secrets.mailbox_gmail_service_account_json): the values the chart
	// renders into each service's Secret.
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

// RecordUniConfig returns uc's record: the document without its secrets'
// values, which secret_versions still names. It is what a pipeline keeps as a
// candidate and as known good, non-secret and reproducible.
func RecordUniConfig(uc *protoOperatorV1.UniConfig) *protoOperatorV1.UniConfig {
	r := proto.Clone(uc).(*protoOperatorV1.UniConfig)
	r.Secrets = nil
	return r
}

// UniConfigDigest identifies a uni-config by its record: the sha256 of the
// record's deterministic binary encoding, as "sha256:<hex>". The same record
// always has the same digest, and a document applied with the values of its
// secret versions has the digest of its record.
func UniConfigDigest(uc *protoOperatorV1.UniConfig) (string, error) {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(RecordUniConfig(uc))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// RedactedUniConfig is the only form of a uni-config a person or a model is
// shown: the generated RedactUniConfig (tacplus-dev/tacplus#274), every secret
// value REDACTED and its version still named.
func RedactedUniConfig(uc *protoOperatorV1.UniConfig) ([]byte, error) {
	return protoOperatorV1.UniConfigToYAML(protoOperatorV1.RedactUniConfig(uc))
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
			if md.ReservedNames().Has(protoreflect.Name(k)) {
				p += " (retired)"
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

// unknownBinaryFields is unknownFields for a binary message: the field numbers
// it carried that its descriptor does not declare.
func unknownBinaryFields(m protoreflect.Message, at string) []string {
	var out []string
	if len(m.GetUnknown()) > 0 {
		out = append(out, joinFieldPath(at, "<unknown field number>"))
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

// UniConfigOperator parses the uni-config's operator part, operator.yaml's
// text, as the operator Config, refusing an unknown or retired key by its path
// (operator.topology.kmaker_nodes) as it would in a typed field.
func UniConfigOperator(uc *protoOperatorV1.UniConfig) (*protoOperator.Config, error) {
	text := uc.GetOperator()
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("uni-config: operator is required")
	}
	var tree any
	if err := yaml.Unmarshal([]byte(text), &tree); err != nil {
		return nil, fmt.Errorf("uni-config: operator: %w", err)
	}
	md := (&protoOperator.Config{}).ProtoReflect().Descriptor()
	if unknown := unknownFields(md, tree, "operator"); len(unknown) > 0 {
		return nil, fmt.Errorf("uni-config: unknown field(s): %s", strings.Join(unknown, ", "))
	}
	op, err := protoOperator.ConfigFromBytes([]byte(text))
	if err != nil {
		return nil, fmt.Errorf("uni-config: operator: %w", err)
	}
	return op, nil
}

// checkUniConfig refuses a uni-config with a required part missing, secret
// material outside secrets, a secret a configured feature needs without its
// version (or, applied, its value), a secret version that is not immutable, or
// a services key that cannot name a file. A record (applied false) holds no
// secret value at all.
func checkUniConfig(uc *protoOperatorV1.UniConfig, applied bool) error {
	op, err := UniConfigOperator(uc)
	if err != nil {
		return err
	}
	if len(op.GetTenants()) != 0 {
		return fmt.Errorf("uni-config: operator.tenants is tenant existence, not deployment configuration")
	}
	if len(op.GetTenantIds()) != 0 {
		return fmt.Errorf("uni-config: operator.tenant_ids is tenant existence, not deployment configuration")
	}
	// The committed part carries no secret: each of these is a secret
	// version's, under secrets.crypto.
	if op.GetPki() != nil {
		return fmt.Errorf("uni-config: operator.pki is secret material: it belongs in secrets.crypto")
	}
	if op.GetLlmCredential() != "" {
		return fmt.Errorf("uni-config: operator.llm_credential is secret material: it belongs in secrets.crypto")
	}
	if op.GetGitlabRegistryToken() != "" {
		return fmt.Errorf("uni-config: operator.gitlab_registry_token is secret material: it belongs in secrets.crypto")
	}
	for i, provider := range op.GetClusterOauth().GetProviders() {
		if provider.GetClientSecret() != "" {
			return fmt.Errorf("uni-config: operator.cluster_oauth.providers[%d].client_secret is secret material", i)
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

	for _, name := range sortedKeys(uc.GetServices()) {
		if !serviceNameRe.MatchString(name) {
			return fmt.Errorf("uni-config: services key %q is not a service name", name)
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
	if text, ok := uc.GetServices()["oauth"]; ok {
		if oc, err := protoOauth.ConfigFromBytes([]byte(text)); err == nil {
			for _, p := range oc.GetProviders() {
				if p.GetApple() != nil {
					required = append(required, struct{ field, why string }{"oauth_apple_signin_key_p8", fmt.Sprintf("oauth provider %q is a Sign in with Apple provider", p.GetName())})
					break
				}
			}
		}
	}
	if text, ok := uc.GetServices()["mailbox"]; ok {
		if mc, err := protoMailbox.ConfigFromBytes([]byte(text)); err == nil && mc.GetGmail() != nil {
			required = append(required, struct{ field, why string }{"mailbox_gmail_service_account_json", "mailbox's gmail is set"})
		}
	}
	for _, r := range required {
		if versions[r.field] == "" {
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
		if versions[field] == "" {
			return fmt.Errorf("uni-config: secrets.%s has no version in secret_versions: a value no record can name is not reproducible", field)
		}
	}
	crypto, err := protoOperator.ConfigFromBytes([]byte(uc.GetSecrets().GetCrypto()))
	if err != nil {
		return fmt.Errorf("uni-config: secrets.crypto is not a crypto.yaml: %w", err)
	}
	if len(crypto.GetPki().GetRootCa().GetChain()) == 0 {
		return fmt.Errorf("uni-config: secrets.crypto: pki.root_ca is required")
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
// (operator.yaml, images.yaml, services/, secret-versions.yaml) plus, if
// present, its crypto.yaml and service-secrets.yaml, into a uni-config.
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

	uc := &protoOperatorV1.UniConfig{
		Operator:       string(opText),
		Services:       map[string]string{},
		OpaPolicies:    map[string]string{},
		Secrets:        secrets,
		SecretVersions: versions,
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

	tenantDirs, err := os.ReadDir(filepath.Join(dir, "tenants"))
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("reading tenants/: %w", err)
	}
	var tenantConfigs []string
	for _, e := range tenantDirs {
		if e.IsDir() {
			tenantConfigs = append(tenantConfigs, filepath.Join("tenants", e.Name()))
		}
	}
	if len(tenantConfigs) > 0 {
		return nil, fmt.Errorf("%s: a tenant's configuration is that tenant's own uni-config, never the deployment's", strings.Join(tenantConfigs, ", "))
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

// ExpandUniConfig writes a parsed uni-config into dir as the config directory
// the rest of the operator reads. dir must not exist yet, be empty, or be one
// ExpandUniConfig wrote, which it replaces whole: two deployments' files, or
// two uni-configs', must never mix. The secret files are readable by their
// owner only.
func ExpandUniConfig(uc *protoOperatorV1.UniConfig, dir string) error {
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		// A directory this expanded before (the in-cluster operator's
		// working directory, which outlives its container's restart on a new
		// uni-config) is replaced whole; any other is refused.
		if _, err := os.Stat(filepath.Join(dir, uniConfigExpandedMarker)); err != nil {
			return fmt.Errorf("expanding the uni-config: %s is not empty", dir)
		}
		for _, e := range entries {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return fmt.Errorf("expanding the uni-config: %w", err)
			}
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("expanding the uni-config: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, uniConfigExpandedMarker), nil, 0o600); err != nil {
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
			return fmt.Errorf("uni-config: secrets.crypto is not a crypto.yaml: %w", err)
		}
		crypto.LlmCredentialServices = dedupe(append(crypto.LlmCredentialServices, op.GetLlmCredentialServices()...))
		if err := writeConfigYAML(filepath.Join(dir, OperatorCryptoFile), crypto, 0o600); err != nil {
			return err
		}
	}
	if len(op.GetImageDigests()) > 0 {
		if err := writeConfigYAML(filepath.Join(dir, OperatorImagesFile), &protoOperator.Config{ImageDigests: op.GetImageDigests()}, 0o644); err != nil {
			return err
		}
	}

	data, err := protoOperatorV1.SecretsToYAML(serviceSecretsOf(s))
	if err != nil {
		return fmt.Errorf("marshaling %s: %w", ServiceSecretsFile, err)
	}
	if err := os.WriteFile(filepath.Join(dir, ServiceSecretsFile), data, 0o600); err != nil {
		return err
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

func writeConfigYAML(p string, cfg *protoOperator.Config, mode os.FileMode) error {
	data, err := protoOperator.ConfigToYAML(cfg)
	if err != nil {
		return fmt.Errorf("marshaling %s: %w", filepath.Base(p), err)
	}
	return os.WriteFile(p, data, mode)
}

func writeFileAll(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o644)
}

// LoadServiceSecrets reads the services' own Secrets messages from an expanded
// uni-config. A directory without the file (one not expanded from a
// uni-config) has none, and their Secrets render with empty keys.
func LoadServiceSecrets(dir string) (*protoOperatorV1.Secrets, error) {
	data, err := os.ReadFile(filepath.Join(dir, ServiceSecretsFile))
	if os.IsNotExist(err) {
		return &protoOperatorV1.Secrets{}, nil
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
		MailboxGmailServiceAccountJson: s.GetMailboxGmailServiceAccountJson(),
	}
}

// ValidateUniConfig is what the pipeline's diff stage runs before apply: the
// document parses (ParseUniConfig), and the deployment it defines builds the
// way generate builds it, each service's config checked against that
// service's Config, with every image it deploys pinned by digest.
func ValidateUniConfig(data []byte) error {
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
	if err := EnsureServiceDelegates(dir, cfg); err != nil {
		return fmt.Errorf("uni-config: %w", err)
	}
	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		return fmt.Errorf("uni-config: %w", err)
	}
	g, err := newGenerator(dir, nil)
	if err != nil {
		return err
	}
	charts, err := g.WithKernelConfig(dc.Kernel).Generate(cfg, 0, false)
	if err != nil {
		return fmt.Errorf("uni-config: %w", err)
	}
	if cfg.GetLocalImages() == "" {
		if unpinned := unpinnedImages(charts); len(unpinned) > 0 {
			return fmt.Errorf("uni-config: every image is pinned by digest (operator.image_digests), and these are not: %s", strings.Join(unpinned, ", "))
		}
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

// imageLine is an image a chart file names outright, not through a values
// reference.
var imageLine = regexp.MustCompile(`(?m)^\s*-?\s*image:\s*"?([^"\s{][^"\s]*)"?\s*$`)

// unpinnedImages lists, sorted, every image the charts deploy that is not
// pinned by digest: each resolves a mutable tag at deploy time.
func unpinnedImages(charts *helm.Charts) []string {
	seen := map[string]bool{}
	for _, data := range charts.Files {
		for _, m := range imageLine.FindAllSubmatch(data, -1) {
			if ref := string(m[1]); !strings.Contains(ref, "@sha256:") {
				seen[ref] = true
			}
		}
	}
	return sortedKeys(seen)
}

// readUniConfigSource reads a uni-config from a file, or from stdin for "-",
// so the pipeline can hand it over without writing it anywhere.
func readUniConfigSource(src string, stdin io.Reader) ([]byte, error) {
	if src == "-" {
		return io.ReadAll(stdin)
	}
	return os.ReadFile(src)
}

// newGenerator returns the chart generator for a config directory: the
// registry's tenant-owned and pinned services, and the service secrets an
// expanded uni-config holds. An empty dir (a bundle) gives no service secrets.
func newGenerator(dir string, resolver helm.TagResolver) (*helm.Generator, error) {
	tenantOwned, err := TenantOwnedServices()
	if err != nil {
		return nil, fmt.Errorf("reading tenant-owned services from registry: %w", err)
	}
	pinnedTenant, err := PinnedTenantServices()
	if err != nil {
		return nil, fmt.Errorf("reading pinned-tenant services from registry: %w", err)
	}
	g := helm.New(CurrentSeries(), CurrentMajorMinor(), resolver, tenantOwned, pinnedTenant)
	if dir == "" {
		return g, nil
	}
	secrets, err := LoadServiceSecrets(dir)
	if err != nil {
		return nil, err
	}
	g.SetSecrets(secrets)
	return g, nil
}
