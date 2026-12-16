package bootstrap

import (
	"fmt"
	"os"
	"path/filepath"

	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

const (
	OperatorSettingsFile = "operator.yaml"
	OperatorCryptoFile   = "crypto.yaml"
	// OperatorImagesFile is the release manifest scripts/promote.sh writes: an
	// operator Config carrying only image_digests.
	OperatorImagesFile   = "images.yaml"
	OperatorBootstrapDir = "bootstrap"
)

// LoadConfig loads operator.yaml, crypto.yaml and images.yaml from cfgDir,
// deserializes each as OperatorConfig, and deep-merges them. Missing files are
// silently skipped.
func LoadConfig(cfgDir string) (*protoOperator.Config, error) {
	cfg := &protoOperator.Config{}

	settingsPath := filepath.Join(cfgDir, OperatorSettingsFile)
	if data, err := os.ReadFile(settingsPath); err == nil {
		if err := refuseRetiredLetsencrypt(data); err != nil {
			return nil, fmt.Errorf("%s: %w", OperatorSettingsFile, err)
		}
		if err := refuseRetiredExternalIP(data); err != nil {
			return nil, fmt.Errorf("%s: %w", OperatorSettingsFile, err)
		}
		if err := refuseRetiredStratumTopology(data); err != nil {
			return nil, fmt.Errorf("%s: %w", OperatorSettingsFile, err)
		}
		if err := refuseRetiredPersonalauth(data); err != nil {
			return nil, fmt.Errorf("%s: %w", OperatorSettingsFile, err)
		}
		part, err := protoOperator.ConfigFromBytes(data)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", OperatorSettingsFile, err)
		}
		proto.Merge(cfg, part)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("reading %s: %w", OperatorSettingsFile, err)
	}

	cryptoPath := filepath.Join(cfgDir, OperatorCryptoFile)
	if data, err := os.ReadFile(cryptoPath); err == nil {
		part, err := protoOperator.ConfigFromBytes(data)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", OperatorCryptoFile, err)
		}
		proto.Merge(cfg, part)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("reading %s: %w", OperatorCryptoFile, err)
	}

	imagesPath := filepath.Join(cfgDir, OperatorImagesFile)
	if data, err := os.ReadFile(imagesPath); err == nil {
		part, err := protoOperator.ConfigFromBytes(data)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", OperatorImagesFile, err)
		}
		proto.Merge(cfg, part)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("reading %s: %w", OperatorImagesFile, err)
	}

	// proto.Merge appends repeated fields rather than replacing them, so a
	// field carried by BOTH files arrives duplicated. llm_credential_services
	// is the only repeated field either writer can emit into either file
	// (SaveSettings nils it, SaveCrypto populates it), which makes it the one
	// that duplicates whenever an operator.yaml predates that split. It is a
	// set of app service names, so order does not carry meaning beyond
	// determinism — keep first occurrence, drop the rest.
	cfg.LlmCredentialServices = dedupe(cfg.LlmCredentialServices)

	return cfg, nil
}

// dedupe returns in with duplicate entries removed, preserving first-seen order.
func dedupe(in []string) []string {
	if len(in) == 0 {
		return in
	}
	seen := make(map[string]bool, len(in))
	out := in[:0]
	for _, v := range in {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// SaveSettings writes operator.yaml. PKI material and the shared LLM
// credential are stripped before writing (they live in crypto.yaml), and so
// are image digests (they live in images.yaml).
func SaveSettings(cfgDir string, cfg *protoOperator.Config) error {
	if err := os.MkdirAll(cfgDir, configDirMode); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}

	settings := proto.Clone(cfg).(*protoOperator.Config)
	settings.Pki = nil
	settings.LlmCredential = ""
	settings.LlmCredentialServices = nil
	settings.ImageDigests = nil

	data, err := protoOperator.ConfigToYAML(settings)
	if err != nil {
		return fmt.Errorf("marshaling operator.yaml: %w", err)
	}

	return writeConfigFile(filepath.Join(cfgDir, OperatorSettingsFile), data)
}

// SaveCrypto writes PKI material and the shared LLM credential to crypto.yaml.
// All other fields are stripped before writing (they live in operator.yaml).
func SaveCrypto(cfgDir string, cfg *protoOperator.Config) error {
	if err := os.MkdirAll(cfgDir, configDirMode); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}

	crypto := &protoOperator.Config{
		Pki:                   cfg.Pki,
		LlmCredential:         cfg.LlmCredential,
		LlmCredentialServices: cfg.LlmCredentialServices,
	}

	data, err := protoOperator.ConfigToYAML(crypto)
	if err != nil {
		return fmt.Errorf("marshaling crypto.yaml: %w", err)
	}

	return os.WriteFile(filepath.Join(cfgDir, OperatorCryptoFile), data, 0600)
}

// refuseRetiredLetsencrypt reports an operator.yaml that still sets
// tls.letsencrypt. The field is reserved now (the pipeline delivers the edge
// certificate; tacplus-dev/roadmap
// decisions/certificates-by-pipeline-2026-11-03.md), and ConfigFromBytes drops
// unknown fields, so without this a deployment that asked for letsencrypt
// would start quietly on the cluster-CA edge certificate. Data that is not a
// YAML (or JSON) map is left to ConfigFromBytes to report.
func refuseRetiredLetsencrypt(data []byte) error {
	var settings struct {
		Tls map[string]any `yaml:"tls"`
	}
	if err := yaml.Unmarshal(data, &settings); err != nil {
		return nil
	}
	if _, ok := settings.Tls["letsencrypt"]; ok {
		return fmt.Errorf("tls.letsencrypt is retired: the deployment's pipeline delivers the edge certificate and the gateway serves only that chain (tacplus-dev/roadmap decisions/certificates-by-pipeline-2026-11-03.md); remove tls.letsencrypt and tls.email")
	}
	return nil
}

// refuseRetiredExternalIP reports an operator.yaml that still sets
// external_ip, in either spelling ConfigFromBytes accepts. The field is
// reserved now: only the cloud's proxy load balancer is public and it holds the
// address, the gateway's Service a ClusterIP behind a standalone NEG
// (tacplus-dev/roadmap decisions/network-exposure-2026-11-03.md, addendum "we
// terminate TLS, not the cloud"; #22). Without this the key would be dropped
// and the deployment would start with no Service on the address it names.
func refuseRetiredExternalIP(data []byte) error {
	var settings map[string]any
	if err := yaml.Unmarshal(data, &settings); err != nil {
		return nil
	}
	for _, k := range []string{"external_ip", "externalIp"} {
		if _, ok := settings[k]; ok {
			return fmt.Errorf("external_ip is retired: only the cloud's proxy load balancer is public and it holds the address, with the gateway behind it as a standalone NEG (tacplus-dev/roadmap decisions/network-exposure-2026-11-03.md); remove external_ip")
		}
	}
	return nil
}

// refuseRetiredStratumTopology reports an operator.yaml that still sets the
// shared Stratum's topology.stratum_nodes, topology.stratum_search_nodes or
// stratum_disk_persistence, in either spelling ConfigFromBytes accepts. The
// fields are reserved now: Stratum is per tenant and in memory, the redo
// service its durability (tacplus-dev/roadmap
// decisions/stratum-per-tenant-2026-10-25.md, #2), and each tenant's member
// count is topology.stratum_members. Without this the keys would be dropped and
// a deployment that asked for three writers would start one member per tenant.
func refuseRetiredStratumTopology(data []byte) error {
	var settings map[string]any
	if err := yaml.Unmarshal(data, &settings); err != nil {
		return nil
	}
	topology, _ := settings["topology"].(map[string]any)
	retired := func(m map[string]any, key, camel string) error {
		_, snake := m[key]
		_, lower := m[camel]
		if !snake && !lower {
			return nil
		}
		return fmt.Errorf("%s is retired: Stratum is per tenant and in memory, the redo service its durability (tacplus-dev/roadmap decisions/stratum-per-tenant-2026-10-25.md); remove %s, and set topology.stratum_members for each tenant's member count (default 1)", key, key)
	}
	if err := retired(topology, "stratum_nodes", "stratumNodes"); err != nil {
		return err
	}
	if err := retired(topology, "stratum_search_nodes", "stratumSearchNodes"); err != nil {
		return err
	}
	return retired(settings, "stratum_disk_persistence", "stratumDiskPersistence")
}

// refuseRetiredPersonalauth reports an operator.yaml that still sets
// optional_services.personalauth or topology.personalauth_nodes, in either
// spelling ConfigFromBytes accepts. personalauth went to the boneyard
// (tacplus-dev/roadmap items/tacplus-registry-and-floor.md) and both fields are
// reserved now; without this the keys would be dropped and a deployment that
// asked for the device login broker would start without one.
func refuseRetiredPersonalauth(data []byte) error {
	var settings map[string]any
	if err := yaml.Unmarshal(data, &settings); err != nil {
		return nil
	}
	for _, f := range []struct{ parent, parentCamel, key, camel string }{
		{"optional_services", "optionalServices", "personalauth", "personalauth"},
		{"topology", "topology", "personalauth_nodes", "personalauthNodes"},
	} {
		for _, parent := range []string{f.parent, f.parentCamel} {
			m, _ := settings[parent].(map[string]any)
			_, snake := m[f.key]
			_, lower := m[f.camel]
			if snake || lower {
				return fmt.Errorf("%s.%s: personalauth is retired: it went to the boneyard and no image of it is published (tacplus-dev/roadmap items/tacplus-registry-and-floor.md); remove %s.%s", f.parent, f.key, f.parent, f.key)
			}
		}
	}
	return nil
}

// retiredPKIKeys are crypto.yaml keys under pki whose fields are reserved now
// but which held private keys in files already written. Each is listed in
// both spellings ConfigFromBytes accepts.
var retiredPKIKeys = []string{"kmaker_signing_ca", "kmakerSigningCa"}

// cryptoHoldsRetiredKeys reports whether cfgDir's crypto.yaml still carries a
// retired private key. LoadConfig drops unknown fields, so the key never
// reaches cfg and nothing would rewrite the file on its own; a caller that
// sees true saves crypto.yaml again. An unreadable file reports false:
// LoadConfig has already reported it.
func cryptoHoldsRetiredKeys(cfgDir string) bool {
	data, err := os.ReadFile(filepath.Join(cfgDir, OperatorCryptoFile))
	if err != nil {
		return false
	}
	var crypto struct {
		Pki map[string]any `yaml:"pki"`
	}
	if err := yaml.Unmarshal(data, &crypto); err != nil {
		return false
	}
	for _, k := range retiredPKIKeys {
		if _, ok := crypto.Pki[k]; ok {
			return true
		}
	}
	return false
}

// Issuer computes the full issuer URL from cfg.Fqdn and cfg.Port.
// Port 443 is omitted (standard HTTPS). Defaults to localhost:8443.
func Issuer(cfg *protoOperator.Config) string {
	fqdn := cfg.Fqdn
	if fqdn == "" {
		fqdn = "localhost"
	}
	port := cfg.Port
	if port == 0 {
		port = 8443
	}
	if port == 443 {
		return "https://" + fqdn
	}
	return fmt.Sprintf("https://%s:%d", fqdn, port)
}

// ValidateConfig checks that cfg is internally consistent for deployment.
func ValidateConfig(cfg *protoOperator.Config) error {
	// Leave room under the service container limits for non-heap memory.
	m := cfg.GetRuntimeMemory()
	for _, b := range []struct {
		field                string
		size, limit, initial uint32
	}{
		{"kernel_heap_mib", m.GetKernelHeapMib(), 1024, m.GetJavaInitialMib()},
		{"eventbus_heap_mib", m.GetEventbusHeapMib(), 2048, m.GetJavaInitialMib()},
		{"stratum_heap_mib", m.GetStratumHeapMib(), 2048, m.GetJavaInitialMib()},
		{"redo_limit_mib", m.GetRedoLimitMib(), 512, 0},
		{"blobstore_limit_mib", m.GetBlobstoreLimitMib(), 512, 0},
	} {
		if b.size >= b.limit {
			return fmt.Errorf("runtime_memory.%s must be below the container limit of %d MiB", b.field, b.limit)
		}
		if b.size > 0 && b.initial > b.size {
			return fmt.Errorf("runtime_memory.java_initial_mib exceeds %s", b.field)
		}
	}
	if cfg.Fqdn == "" {
		return fmt.Errorf("fqdn is required — run 'schematic-operator init cluster --fqdn <fqdn>'")
	}
	if cfg.Pki == nil || cfg.Pki.RootCa == nil || len(cfg.Pki.RootCa.Chain) == 0 {
		return fmt.Errorf("pki.root_ca is required — run 'schematic-operator init ca' first")
	}
	if cfg.Tls != nil {
		if cfg.Tls.Ca == nil || len(cfg.Tls.Ca.Chain) == 0 {
			return fmt.Errorf("tls.ca is required when tls is set")
		}
	}
	if cfg.GetMode() == protoOperator.OperatorMode_GENERATE_ONLY {
		if cfg.Topology != nil && cfg.Topology.GatewayNodes == 0 {
			return fmt.Errorf("topology.gateway_nodes must be set explicitly in GENERATE_ONLY mode")
		}
	}
	return nil
}
