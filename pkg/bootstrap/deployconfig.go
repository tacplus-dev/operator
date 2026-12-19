package bootstrap

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/tacplus-dev/operator/pkg/helm"
	protoGateway "github.com/tacplus-dev/operator/tacplus/types/services/gateway"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoHost "github.com/tacplus-dev/operator/tacplus/types/sys/host"
	protoX509 "github.com/tacplus-dev/operator/tacplus/types/sys/x509"
)

var (
	kernelGRPCPort = int32(protoKernel.DefaultListenerPort)
	gatewayPort    = int32(protoGateway.DefaultTcpListenerPort)
)

func defaultLoggerFields() map[string]any {
	return map[string]any{
		"format":       "format-json",
		"level":        "level-debug",
		"output_paths": []string{"stdout"},
	}
}

func applyServiceDefaults(fields map[string]any) {
	fields["listen_address"] = map[string]any{"host": "0.0.0.0", "port": int64(8443)}
	fields["max_request_size"] = int64(10 * 1024 * 1024)
	fields["request_timeout_seconds"] = int64(30)
	fields["shutdown_timeout_seconds"] = int64(30)
	fields["logger"] = defaultLoggerFields()
}

func normalizeBase64URLNoPad(encoded string) (string, error) {
	decoders := []*base64.Encoding{
		base64.RawURLEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.StdEncoding,
	}
	for _, decoder := range decoders {
		if decoded, err := decoder.DecodeString(encoded); err == nil {
			return base64.RawURLEncoding.EncodeToString(decoded), nil
		}
	}
	return "", fmt.Errorf("invalid base64 payload")
}

func normalizeBase64Field(m map[string]any) error {
	raw, ok := m["base64"]
	if !ok {
		return nil
	}
	encoded, ok := raw.(string)
	if !ok || encoded == "" {
		return nil
	}
	normalized, err := normalizeBase64URLNoPad(encoded)
	if err != nil {
		return err
	}
	m["base64"] = normalized
	return nil
}

// BuildBackendFields returns the backend connection YAML map fields
// (endpoints, trusted_cas, public_root_certs, spiffe_trust_domain,
// location_path, k8s_token_file) for services connecting to kernel. Service
// bootstrap now uses projected Kubernetes tokens, so no service cred_pair
// private key is emitted into bootstrap config: k8s_token_file names the one
// the chart projects (withKernelServiceAuth), which tacplus 2.8's chassis
// reads from here, no longer from KERNEL_K8S_TOKEN_FILE (tacplus#262, #78). A
// 2.6 chassis ignores the field.
// publicRoots is the fleet's public_root_certs (PublicRootsFile), the same
// in every service's file; empty emits none.
func BuildBackendFields(trustedCAs, publicRoots []*protoX509.X509Cert, endpoints []*protoHost.Host, spiffeTrustDomain, locationPath string) (map[string]any, error) {
	trustedCAsSlice, err := x509CertsYAML(trustedCAs, "trusted CA")
	if err != nil {
		return nil, err
	}
	publicRootsSlice, err := x509CertsYAML(publicRoots, "public root")
	if err != nil {
		return nil, err
	}

	var endpointsSlice []any
	for _, ep := range endpoints {
		endpointsSlice = append(endpointsSlice, map[string]any{
			"host": ep.Host,
			"port": int64(ep.Port),
		})
	}

	out := map[string]any{
		"endpoints":      endpointsSlice,
		"trusted_cas":    trustedCAsSlice,
		"k8s_token_file": helm.KernelServiceTokenFile,
	}
	if len(publicRootsSlice) > 0 {
		out["public_root_certs"] = publicRootsSlice
	}
	if spiffeTrustDomain != "" {
		out["spiffe_trust_domain"] = spiffeTrustDomain
	}
	if locationPath != "" {
		out["location_path"] = locationPath
	}
	return out, nil
}

// x509CertsYAML renders certs as the YAML values of a repeated x509.X509Cert
// field, through the generated marshaller.
func x509CertsYAML(certs []*protoX509.X509Cert, what string) ([]any, error) {
	var out []any
	for _, c := range certs {
		cYAML, err := protoX509.X509CertToYAML(c)
		if err != nil {
			return nil, fmt.Errorf("marshaling %s: %w", what, err)
		}
		var cMap map[string]any
		if err := yaml.Unmarshal(cYAML, &cMap); err != nil {
			return nil, fmt.Errorf("unmarshaling %s YAML: %w", what, err)
		}
		if err := normalizeBase64Field(cMap); err != nil {
			return nil, fmt.Errorf("normalizing %s base64: %w", what, err)
		}
		out = append(out, cMap)
	}
	return out, nil
}

// GatewayOptions holds user-configurable gateway settings from services/gateway.yaml.
type GatewayOptions struct {
	EnableTCP       bool
	EnableQUIC      bool
	Hostnames       []string
	ExternalCertPEM string
	ExternalKeyPEM  string
	RootCAs         []*protoX509.X509Cert
}

// BuildGatewayServiceConfig generates the serviceconfig YAML for gateway.
func BuildGatewayServiceConfig(
	trustedCAs, publicRoots []*protoX509.X509Cert,
	opts GatewayOptions,
	spiffeTrustDomain string,
	locationPath string,
	endpoints ...*protoHost.Host,
) ([]byte, error) {
	config, err := BuildBackendFields(trustedCAs, publicRoots, endpoints, spiffeTrustDomain, locationPath)
	if err != nil {
		return nil, err
	}

	config["tcp_listener"] = map[string]any{"host": "0.0.0.0", "port": int64(gatewayPort)}
	config["quic_listener"] = map[string]any{"host": "0.0.0.0", "port": int64(gatewayPort)}
	config["max_request_size"] = int64(10 * 1024 * 1024)
	config["request_timeout_seconds"] = int64(30)
	config["shutdown_timeout_seconds"] = int64(30)
	config["logger"] = defaultLoggerFields()
	config["enable_tcp"] = opts.EnableTCP
	config["enable_quic"] = opts.EnableQUIC
	config["external_tls_mode"] = "EXTERNAL_TLS_MODE_CERT_CHAIN"
	if len(opts.Hostnames) > 0 {
		config["external_hostnames"] = opts.Hostnames
	}
	if opts.ExternalCertPEM != "" {
		config["external_cert_pem"] = opts.ExternalCertPEM
	}
	if opts.ExternalKeyPEM != "" {
		config["external_key_pem"] = opts.ExternalKeyPEM
	}
	if len(opts.RootCAs) > 0 {
		var rootCASlice []any
		for _, ca := range opts.RootCAs {
			caYAML, err := protoX509.X509CertToYAML(ca)
			if err != nil {
				return nil, fmt.Errorf("marshaling gateway root CA: %w", err)
			}
			var caMap map[string]any
			if err := yaml.Unmarshal(caYAML, &caMap); err != nil {
				return nil, fmt.Errorf("unmarshaling gateway root CA YAML: %w", err)
			}
			if err := normalizeBase64Field(caMap); err != nil {
				return nil, fmt.Errorf("normalizing gateway root CA base64: %w", err)
			}
			rootCASlice = append(rootCASlice, caMap)
		}
		config["root_ca"] = rootCASlice
	}

	return yaml.Marshal(config)
}

// LoadGatewayOptions reads the gateway service config and returns options.
// Returns defaults (both enabled) if the file doesn't exist or is empty.
func LoadGatewayOptions(servicesDir string) GatewayOptions {
	opts := GatewayOptions{EnableTCP: true, EnableQUIC: true}

	data, err := os.ReadFile(filepath.Join(servicesDir, "gateway.yaml"))
	if err != nil {
		return opts
	}

	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil || len(raw) == 0 {
		return opts
	}

	if v, ok := raw["enable_tcp"]; ok {
		if b, ok := v.(bool); ok {
			opts.EnableTCP = b
		}
	}
	if v, ok := raw["enable_quic"]; ok {
		if b, ok := v.(bool); ok {
			opts.EnableQUIC = b
		}
	}
	return opts
}

// LoadDeployList reads a deploy.list file from the config directory.
// Returns nil if the file does not exist (no filtering).
func LoadDeployList(cfgDir string) (map[string]bool, error) {
	data, err := os.ReadFile(filepath.Join(cfgDir, "deploy.list"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading deploy.list: %w", err)
	}

	allowed := make(map[string]bool)
	for _, line := range splitLines(string(data)) {
		if line == "" || line[0] == '#' {
			continue
		}
		parts := splitPath(line)
		allowed[parts[len(parts)-1]] = true
	}
	return allowed, nil
}
