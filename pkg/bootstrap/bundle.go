package bootstrap

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/validation"

	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

var bootstrapKeyRe = regexp.MustCompile(`^bootstrap(\d+)$`)

// Bundle is the self-contained single-file deployment artifact produced by
// 'operator build'. It embeds the operator config, PKI material, and all
// fully-rendered per-service configs so that deployment needs no config dir.
type Bundle struct {
	// Version is the operator binary version embedded at build time.
	Version string `yaml:"version"`
	// BuiltAt is the Unix timestamp when the bundle was built.
	BuiltAt int64 `yaml:"built_at"`
	// Config is the operator.yaml content (settings only, no PKI).
	Config string `yaml:"config"`
	// Crypto is the crypto.yaml content (PKI material only).
	Crypto string `yaml:"crypto"`
	// CACert is the PEM-encoded root CA certificate.
	CACert string `yaml:"ca_cert"`
	// Services maps service name to its fully-rendered bootstrap YAML config.
	// Kernel nodes are keyed as "bootstrap0", "bootstrap1", etc.
	Services map[string]string `yaml:"services"`
	// ServiceConfigs maps service name to an optional runtime/service-local
	// YAML config that must be mounted separately from BOOTSTRAP_CONFIG.
	ServiceConfigs map[string]string `yaml:"service_configs,omitempty"`
}

// BuildBundle runs BuildDeployConfigs for cfgDir and returns a Bundle
// containing the fully-rendered output. This is the 'operator build' core.
func BuildBundle(cfgDir string) (*Bundle, error) {
	dc, err := BuildDeployConfigs(cfgDir)
	if err != nil {
		return nil, err
	}

	// Split config into settings (no PKI) and crypto (PKI only) for the bundle.
	settingsOnly := proto.Clone(dc.Cfg).(*protoOperator.Config)
	settingsOnly.Pki = nil
	settingsYAML, err := protoOperator.ConfigToYAML(settingsOnly)
	if err != nil {
		return nil, fmt.Errorf("serializing operator config: %w", err)
	}

	cryptoOnly := &protoOperator.Config{Pki: dc.Cfg.Pki}
	cryptoYAML, err := protoOperator.ConfigToYAML(cryptoOnly)
	if err != nil {
		return nil, fmt.Errorf("serializing crypto: %w", err)
	}

	svcs := make(map[string]string)
	for i, bsYAML := range dc.BootstrapYAMLs {
		svcs[dc.BootstrapNames[i]] = string(bsYAML)
	}
	for _, pair := range []struct {
		name string
		data []byte
	}{
		{"echo", dc.EchoConfig},
		{"messaging", dc.MessagingConfig},
		{"mailbox", dc.MailboxConfig},
		{"gateway", dc.GatewayConfig},
		{"oauth", dc.OauthConfig},
		{"opa", dc.OpaConfig},
		{redoInstanceName, dc.RedoConfig},
		{"blobstore", dc.BlobstoreConfig},
	} {
		if len(pair.data) > 0 {
			svcs[pair.name] = string(pair.data)
		}
	}
	// Each eventbus replica, each tenant's Stratum member, and the
	// application's own services.
	for name, data := range dc.EventbusConfigs {
		if len(data) > 0 {
			svcs[name] = string(data)
		}
	}
	for name, data := range dc.StratumConfigs {
		if len(data) > 0 {
			svcs[name] = string(data)
		}
	}
	for name, data := range dc.AppConfigs {
		if len(data) > 0 {
			svcs[name] = string(data)
		}
	}

	serviceConfigs := make(map[string]string)

	return &Bundle{
		Version:        Version,
		BuiltAt:        time.Now().Unix(),
		Config:         string(settingsYAML),
		Crypto:         string(cryptoYAML),
		CACert:         string(dc.CACertPEM),
		Services:       svcs,
		ServiceConfigs: serviceConfigs,
	}, nil
}

// LoadBundle reads and parses a bundle YAML file.
func LoadBundle(path string) (*Bundle, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading bundle %s: %w", path, err)
	}
	var b Bundle
	if err := yaml.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("parsing bundle %s: %w", path, err)
	}
	return &b, nil
}

// SaveBundle writes a bundle to a YAML file.
func SaveBundle(b *Bundle, path string) error {
	data, err := yaml.Marshal(b)
	if err != nil {
		return fmt.Errorf("serializing bundle: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), configDirMode); err != nil {
		return fmt.Errorf("creating output directory: %w", err)
	}
	return os.WriteFile(path, data, 0600)
}

// BundleConfig reconstructs an OperatorConfig from a bundle by merging the
// settings and crypto YAML back together.
func BundleConfig(b *Bundle) (*protoOperator.Config, error) {
	cfg := &protoOperator.Config{}
	if b.Config != "" {
		part, err := protoOperator.ConfigFromBytes([]byte(b.Config))
		if err != nil {
			return nil, fmt.Errorf("parsing bundle config: %w", err)
		}
		proto.Merge(cfg, part)
	}
	if b.Crypto != "" {
		part, err := protoOperator.ConfigFromBytes([]byte(b.Crypto))
		if err != nil {
			return nil, fmt.Errorf("parsing bundle crypto: %w", err)
		}
		proto.Merge(cfg, part)
	}
	return cfg, nil
}

// BundleKernelConfig is the kernel Config of the bundle's first kernel node
// (every node's is built from the same one), or nil when the bundle has none.
func BundleKernelConfig(b *Bundle) (*protoKernel.Config, error) {
	bs, ok := b.Services["bootstrap0"]
	if !ok {
		return nil, nil
	}
	k, err := protoKernel.ConfigFromBytes([]byte(bs))
	if err != nil {
		return nil, fmt.Errorf("parsing bundle kernel config: %w", err)
	}
	return k, nil
}

// bundleKeyToValuesKey translates bundle service keys to Helm values keys.
// The bundle stores per-kernel-replica configs as "bootstrap0", "bootstrap1", etc.
// but the Helm chart templates reference .Values.kernel0.config, kernel1.config, etc.
// All other service names pass through unchanged.
func bundleKeyToValuesKey(bundleKey string) string {
	if m := bootstrapKeyRe.FindStringSubmatch(bundleKey); m != nil {
		return "kernel" + m[1]
	}
	return bundleKey
}

// BundleServiceValues converts a bundle's Services map to the Helm values
// format expected by the reconciler/apply flow: map of name → {"config": yaml}.
// Bundle stores kernel configs as "bootstrap0", "bootstrap1", etc. but Helm
// templates reference .Values.kernel0.config, so we translate the keys.
func BundleServiceValues(b *Bundle) map[string]interface{} {
	vals := make(map[string]interface{}, len(b.Services))
	for name, cfg := range b.Services {
		valKey := bundleKeyToValuesKey(name)
		vals[valKey] = map[string]interface{}{"config": cfg}
	}
	for name, cfg := range b.ServiceConfigs {
		entry, ok := vals[name].(map[string]interface{})
		if !ok {
			entry = map[string]interface{}{}
			vals[name] = entry
		}
		entry["serviceConfig"] = cfg
	}
	return vals
}

// serviceConfigsDir is where an expanded bundle keeps its ServiceConfigs,
// apart from configs/ (#83). Its presence marks the layout: a directory
// expanded before it kept them in configs/<svc>-service.yaml, where a service
// named <svc>-service could not be told from them.
const serviceConfigsDir = "service-configs"

// validBundleName refuses a service or service-config name that expand would
// join into a path and pack read back from a file name (#84). Every name
// BuildBundle writes is a Kubernetes object's (bootstrap<i>, eventbus<i>, the
// platform services, <service>[-<tenant>], stratum-<tenant><i>), so a name must
// be an RFC 1123 label: at most 63 of [a-z0-9-], starting and ending with a
// letter or digit. That makes it one path element, never "." or "..", never
// hidden (a leading "." is refused), with no "/", "\" or NUL in it.
func validBundleName(name string) error {
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return fmt.Errorf("%q is not a valid service name: %s", name, strings.Join(errs, "; "))
	}
	return nil
}

// validBundleNames checks every name in b before anything is written.
func validBundleNames(b *Bundle) error {
	var errs []error
	for _, names := range []struct {
		field string
		m     map[string]string
	}{{"services", b.Services}, {"service_configs", b.ServiceConfigs}} {
		for _, name := range slices.Sorted(maps.Keys(names.m)) {
			if err := validBundleName(name); err != nil {
				errs = append(errs, fmt.Errorf("bundle %s: %w", names.field, err))
			}
		}
	}
	return errors.Join(errs...)
}

// ExpandBundle writes the bundle contents into a directory layout:
//
//	<dir>/operator.yaml                — settings (durable)
//	<dir>/crypto.yaml                  — PKI material (durable)
//	<dir>/ca.pem                       — root CA certificate
//	<dir>/configs/<svc>.yaml           — rendered service configs
//	<dir>/service-configs/<svc>.yaml   — service-local configs (written even when empty)
//
// A bundle with a name validBundleName refuses is refused whole, before
// anything is written.
func ExpandBundle(b *Bundle, dir string) error {
	if err := validBundleNames(b); err != nil {
		return err
	}
	for _, sub := range []string{"configs", serviceConfigsDir} {
		if err := os.MkdirAll(filepath.Join(dir, sub), configDirMode); err != nil {
			return fmt.Errorf("creating output dirs: %w", err)
		}
	}

	if err := writeConfigFile(filepath.Join(dir, "operator.yaml"), []byte(b.Config)); err != nil {
		return fmt.Errorf("writing operator.yaml: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "crypto.yaml"), []byte(b.Crypto), 0600); err != nil {
		return fmt.Errorf("writing crypto.yaml: %w", err)
	}
	if err := writeConfigFile(filepath.Join(dir, "ca.pem"), []byte(b.CACert)); err != nil {
		return fmt.Errorf("writing ca.pem: %w", err)
	}

	for name, cfg := range b.Services {
		path := filepath.Join(dir, "configs", name+".yaml")
		if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
			return fmt.Errorf("writing configs/%s.yaml: %w", name, err)
		}
	}
	for name, cfg := range b.ServiceConfigs {
		path := filepath.Join(dir, serviceConfigsDir, name+".yaml")
		if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
			return fmt.Errorf("writing %s/%s.yaml: %w", serviceConfigsDir, name, err)
		}
	}
	return nil
}

// PackBundle reads an expanded bundle directory and produces a Bundle.
// Expects operator.yaml, crypto.yaml, ca.pem, configs/*.yaml and
// service-configs/*.yaml. A directory without service-configs/ was expanded
// before it existed and is read as it was written: configs/<svc>-service.yaml
// is service svc's service-local config.
func PackBundle(dir string) (*Bundle, error) {
	readFile := func(name string) (string, error) {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", name, err)
		}
		return string(data), nil
	}

	config, err := readFile("operator.yaml")
	if err != nil {
		return nil, err
	}
	crypto, err := readFile("crypto.yaml")
	if err != nil {
		return nil, err
	}
	caCert, err := readFile("ca.pem")
	if err != nil {
		return nil, err
	}

	svcs, err := readYAMLDir(dir, "configs")
	if err != nil {
		return nil, err
	}
	serviceConfigs, err := readYAMLDir(dir, serviceConfigsDir)
	if errors.Is(err, fs.ErrNotExist) {
		// The layout before #83.
		serviceConfigs = make(map[string]string)
		for name, data := range svcs {
			if svc, ok := strings.CutSuffix(name, "-service"); ok {
				serviceConfigs[svc] = data
				delete(svcs, name)
			}
		}
	} else if err != nil {
		return nil, err
	}

	return &Bundle{
		Version:        Version,
		BuiltAt:        time.Now().Unix(),
		Config:         config,
		Crypto:         crypto,
		CACert:         caCert,
		Services:       svcs,
		ServiceConfigs: serviceConfigs,
	}, nil
}

// readYAMLDir reads every <name>.yaml file in dir/sub, by name. A name
// validBundleName refuses is an error: expand never writes one.
func readYAMLDir(dir, sub string) (map[string]string, error) {
	entries, err := os.ReadDir(filepath.Join(dir, sub))
	if err != nil {
		return nil, fmt.Errorf("reading %s dir: %w", sub, err)
	}
	out := make(map[string]string)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		if err := validBundleName(strings.TrimSuffix(e.Name(), ".yaml")); err != nil {
			return nil, fmt.Errorf("%s/%s: %w", sub, e.Name(), err)
		}
		data, err := os.ReadFile(filepath.Join(dir, sub, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("reading %s/%s: %w", sub, e.Name(), err)
		}
		out[strings.TrimSuffix(e.Name(), ".yaml")] = string(data)
	}
	return out, nil
}

// --- operator build ---

var buildOutputFile string

var buildCmd = &cobra.Command{
	Use:   "build",
	Short: "Build a self-contained deployment bundle from the config directory",
	Long: `Build reads the operator config directory, renders all service configurations
(including OPA policies embedded in base64), and writes a single YAML bundle file.

The bundle is the canonical deployment artifact. Use it with:
  schematic-operator apply --bundle <file>    deploy to Kubernetes
  schematic-operator bundle expand <file>     unpack to a directory
  schematic-operator generate --bundle <file> write Helm charts from the bundle

Examples:
  schematic-operator build
  schematic-operator build -o /tmp/release.yaml`,
	RunE: runBuild,
}

func init() {
	buildCmd.Flags().StringVarP(&buildOutputFile, "output", "o", "schematic-bundle.yaml", "output bundle file path")
}

func runBuild(cmd *cobra.Command, args []string) error {
	dir := resolveConfigDir()

	bundle, err := BuildBundle(dir)
	if err != nil {
		return err
	}

	if err := SaveBundle(bundle, buildOutputFile); err != nil {
		return err
	}

	fmt.Printf("Bundle written: %s\n", buildOutputFile)
	fmt.Printf("  version:  %s\n", bundle.Version)
	fmt.Printf("  services: %d\n", len(bundle.Services))
	fmt.Printf("\nDeploy with:\n")
	fmt.Printf("  schematic-operator apply --bundle %s\n", buildOutputFile)
	return nil
}

// --- operator bundle ---

var bundleCmd = &cobra.Command{
	Use:   "bundle",
	Short: "Convert between bundle file and directory layout",
}

var bundleExpandCmd = &cobra.Command{
	Use:   "expand <bundle-file> [output-dir]",
	Short: "Expand a bundle file into a directory",
	Long: `Expand unpacks a deployment bundle into a directory containing:
  operator.yaml   — cluster settings
  crypto.yaml     — PKI material (sensitive)
  ca.pem          — root CA certificate
  configs/        — rendered per-service YAML configs
  service-configs/ — service-local YAML configs, by service

Example:
  schematic-operator bundle expand schematic-bundle.yaml ./expanded`,
	Args: cobra.RangeArgs(1, 2),
	RunE: runBundleExpand,
}

var bundlePackCmd = &cobra.Command{
	Use:   "pack <directory> [output-file]",
	Short: "Pack an expanded directory back into a bundle file",
	Long: `Pack reads an expanded bundle directory (from 'bundle expand') and
produces a single bundle YAML file.

Example:
  schematic-operator bundle pack ./expanded schematic-bundle.yaml`,
	Args: cobra.RangeArgs(1, 2),
	RunE: runBundlePack,
}

func runBundleExpand(cmd *cobra.Command, args []string) error {
	bundlePath := args[0]
	outDir := "expanded"
	if len(args) == 2 {
		outDir = args[1]
	}

	b, err := LoadBundle(bundlePath)
	if err != nil {
		return err
	}

	if err := ExpandBundle(b, outDir); err != nil {
		return err
	}

	fmt.Printf("Bundle expanded: %s → %s/\n", bundlePath, outDir)
	fmt.Printf("  operator.yaml\n")
	fmt.Printf("  crypto.yaml\n")
	fmt.Printf("  ca.pem\n")
	fmt.Printf("  configs/ (%d services)\n", len(b.Services))
	return nil
}

func runBundlePack(cmd *cobra.Command, args []string) error {
	dir := args[0]
	outFile := "schematic-bundle.yaml"
	if len(args) == 2 {
		outFile = args[1]
	}

	b, err := PackBundle(dir)
	if err != nil {
		return err
	}

	if err := SaveBundle(b, outFile); err != nil {
		return err
	}

	fmt.Printf("Bundle packed: %s → %s\n", dir, outFile)
	fmt.Printf("  services: %d\n", len(b.Services))
	return nil
}
