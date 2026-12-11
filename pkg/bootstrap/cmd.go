package bootstrap

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var rootCmd = &cobra.Command{
	Use:   "schematic-operator",
	Short: "Schematic cluster operator — deploy, manage, and operate a schematic cluster",
	Long: `schematic-operator is the schematic cluster lifecycle manager.

When run without subcommands it starts in the mode declared by operator.yaml
(default: IN_CLUSTER — continuously reconciles the Kubernetes cluster state).

Modes:
  in-cluster      Run inside Kubernetes, reconcile Helm releases continuously.
                  gateway replicas are auto-set to the number of schedulable nodes.
  generate-only   Generate Helm charts to output_dir and exit. Does not talk to k8s.

Bootstrap workflow:
  schematic-operator init ca                Initialize root CA → crypto.yaml
  schematic-operator init cluster           Initialize cluster PKI + operator.yaml
  schematic-operator init-opa               Generate OPA entitlements policy
  schematic-operator init config <name>     Apply named template from schematic/config repo
  schematic-operator export config <name>   Pack config dir back into a template file
  schematic-operator build                  Build self-contained deployment bundle
  schematic-operator bundle expand <file>   Unpack bundle to directory
  schematic-operator bundle pack <dir>      Pack directory back to bundle
  schematic-operator generate               Generate Helm charts to disk
  schematic-operator apply                  Apply charts to Kubernetes (one-shot)
  schematic-operator apply --bundle <file>  Apply from pre-built bundle

Uni-config:
  schematic-operator validate [--record] <file|->       Validate a document or its record
  schematic-operator uni-config assemble                Assemble a document from --dir
  schematic-operator uni-config record <file|->          Print the record with secret versions
  schematic-operator uni-config digest <file|->          Print the SHA-256 digest of the record
  schematic-operator uni-config show --redacted <file|-> Show the document with secrets redacted
  schematic-operator --uni-config <file|-> [command]    Expand into --dir or a private temporary directory

Management:
  schematic-operator set-image-tag <tag>    Update container image tag
  schematic-operator set-mode <mode>        Switch between in-cluster and generate-only
  schematic-operator set-web-root <path>    Set gateway web root host path
  schematic-operator unset-web-root         Remove web root (use embedded webapp)
  schematic-operator add-api-key <name>     Create an API key credential pair
  schematic-operator add-profile <id>       Create or update an entitlement profile
  schematic-operator approve-tenant <name>  Approve tenant-requests/<name>.yaml as a new tenant
  schematic-operator sync-tenant-rules <name> Sync an existing tenant's oauth.yaml rules into namespace.rego and static.rego
  schematic-operator tenant-routing         Print the tenant sign-in routing table as JSON Lines
  schematic-operator set-deploy-list <file> Set the deploy list filter
  schematic-operator unset-deploy-list      Remove deploy list (deploy all)
  schematic-operator merge <svc> <file>     Deep-merge YAML into a service config
  schematic-operator gen-backend-tokens     Generate OPA backend token policy`,
	RunE: runOperator,
}

var configDir string

func init() {
	rootCmd.PersistentFlags().StringVarP(&configDir, "dir", "c", "", "config directory (default: ./bootstrap or $SCHEMATIC_OPERATOR_DIR)")

	rootCmd.AddCommand(initCmd)
	initCmd.AddCommand(initCACmd)
	initCmd.AddCommand(initClusterCmd)
	initCmd.AddCommand(initConfigCmd)

	rootCmd.AddCommand(generateCmd)
	rootCmd.AddCommand(buildCmd)
	rootCmd.AddCommand(applyCmd)
	rootCmd.AddCommand(bundleCmd)
	bundleCmd.AddCommand(bundleExpandCmd)
	bundleCmd.AddCommand(bundlePackCmd)
	rootCmd.AddCommand(setVersionCmd)
	rootCmd.AddCommand(setModeCmd)
	rootCmd.AddCommand(initOPACmd)
	rootCmd.AddCommand(setWebRootCmd)
	rootCmd.AddCommand(unsetWebRootCmd)
	rootCmd.AddCommand(addApiKeyCmd)
	rootCmd.AddCommand(addProfileCmd)
	rootCmd.AddCommand(approveTenantCmd)
	rootCmd.AddCommand(syncTenantRulesCmd)
	rootCmd.AddCommand(tenantRoutingCmd)
	rootCmd.AddCommand(recoverReleaseCmd)
	rootCmd.AddCommand(setDeployListCmd)
	rootCmd.AddCommand(unsetDeployListCmd)
	rootCmd.AddCommand(mergeCmd)
	rootCmd.AddCommand(genBackendTokensCmd)
	rootCmd.AddCommand(addCredsCmd)
	rootCmd.AddCommand(exportCmd)

	addProfileCmd.Flags().StringArrayVar(&profileGrants, "grant", nil, "per-service RPC grant as service=RPC1,RPC2 (repeatable)")
	addProfileCmd.Flags().BoolVar(&profileAll, "all", false, "grant _ANY on all well-known services")

	addApiKeyCmd.Flags().StringArrayVar(&apiKeyProfiles, "profile", []string{"admin"}, "entitlement profile to assign (repeatable)")
	addApiKeyCmd.Flags().StringArrayVar(&apiKeyClaims, "claim", nil, "custom claim as key=value (repeatable)")
}

// Execute runs the root cobra command.
func Execute() (err error) {
	defer func() {
		if uniConfigTempDir != "" {
			cleanupErr := os.RemoveAll(uniConfigTempDir)
			if err == nil {
				err = cleanupErr
			}
			configDir = ""
			uniConfigTempDir = ""
		}
		loadedUniConfig = nil
	}()
	return rootCmd.Execute()
}

func resolveConfigDir() string {
	if configDir != "" {
		return configDir
	}
	return resolveConfigDirAuto()
}

// --- init-opa ---

var initOPACmd = &cobra.Command{
	Use:   "init-opa",
	Short: "Generate OPA entitlements policy from IDP config",
	Long: `Generates the OPA entitlements policy directory (services/opa/) by reading
the configured IDP providers from services/oauth.yaml.

Each provider's issuer URL becomes a trusted_issuer rule in the ABAC policy.

Edit services/opa/idp/claims.rego after generation to customize
which IDP claims map to which schematic roles.

Example:
  schematic-operator init-opa`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return InitOPA(resolveConfigDir())
	},
}

// --- set-web-root ---

var setWebRootCmd = &cobra.Command{
	Use:   "set-web-root [path]",
	Short: "Set persistent web-root for gateway (read-only mount)",
	Long: `Sets a host path to mount into the gateway container as /webapp (read-only).
The setting persists across 'schematic-operator generate' rebuilds.

Example:
  schematic-operator set-web-root /Users/jody/webapp/dist`,
	Args: cobra.ExactArgs(1),
	RunE: runSetWebRoot,
}

func runSetWebRoot(cmd *cobra.Command, args []string) error {
	dir := resolveConfigDir()
	path := args[0]

	if !filepath.IsAbs(path) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return fmt.Errorf("resolving absolute path: %w", err)
		}
		path = abs
	}

	cfg, err := LoadConfig(dir)
	if err != nil {
		return err
	}
	cfg.WebRoot = path
	if err := SaveSettings(dir, cfg); err != nil {
		return err
	}

	fmt.Printf("Web root set: %s (ro)\n", path)
	fmt.Printf("Run 'schematic-operator generate' to rebuild.\n")
	return nil
}

// --- unset-web-root ---

var unsetWebRootCmd = &cobra.Command{
	Use:   "unset-web-root",
	Short: "Remove web-root setting (revert to embedded webapp)",
	Long:  `Removes the persistent web-root setting. The gateway will use its embedded webapp on next rebuild.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		dir := resolveConfigDir()
		cfg, err := LoadConfig(dir)
		if err != nil {
			return err
		}
		cfg.WebRoot = ""
		if err := SaveSettings(dir, cfg); err != nil {
			return err
		}
		fmt.Printf("Web root removed. Gateway will use embedded webapp.\n")
		fmt.Printf("Run 'schematic-operator generate' to rebuild.\n")
		return nil
	},
}

// --- add-api-key ---

var addApiKeyCmd = &cobra.Command{
	Use:   "add-api-key <name>",
	Short: "Create an API key credential pair",
	Long: `Generates an EC P-256 credential pair for machine-to-machine API key
authentication with the OAuth service.

Creates:
  creds/<name>/creds.yaml   public JWK (registered in oauth config)
  creds/<name>/key.yaml     private key (used by the machine client)

Also adds an api_key entry to services/oauth.yaml and registers a
kernel delegate so the key holder can exchange tokens.

Example:
  schematic-operator add-api-key ci-bot --profile admin
  schematic-operator add-api-key monitoring --profile reader`,
	Args: cobra.ExactArgs(1),
	RunE: runAddApiKey,
}

func runAddApiKey(cmd *cobra.Command, args []string) error {
	dir := resolveConfigDir()
	name := args[0]

	var claims map[string]string
	if len(apiKeyClaims) > 0 {
		claims = make(map[string]string, len(apiKeyClaims))
		for _, c := range apiKeyClaims {
			k, v, ok := strings.Cut(c, "=")
			if !ok {
				return fmt.Errorf("invalid --claim %q: expected key=value", c)
			}
			claims[k] = v
		}
	}

	if err := AddApiKey(dir, name, apiKeyProfiles, claims); err != nil {
		return err
	}

	fmt.Printf("API key created: %s\n", name)
	fmt.Printf("  creds/%s/creds.yaml  (public JWK)\n", name)
	fmt.Printf("  creds/%s/key.yaml    (private key — keep secret)\n", name)
	fmt.Printf("  profiles: %s\n", strings.Join(apiKeyProfiles, ", "))
	if len(claims) > 0 {
		fmt.Printf("  claims:\n")
		for k, v := range claims {
			fmt.Printf("    %s=%s\n", k, v)
		}
	}
	fmt.Printf("\nRun 'schematic-operator generate' to rebuild.\n")
	return nil
}

// --- add-profile ---

var (
	profileGrants []string
	profileAll    bool
)

var addProfileCmd = &cobra.Command{
	Use:   "add-profile <id>",
	Short: "Create or update an entitlement profile",
	Long: `Creates or updates an entitlement profile in services/kernel.yaml.

Profiles map OPA policy output to typed per-service RPC entitlements.
Use --all for full access to all well-known services, or --grant for
fine-grained control.

Idempotent: re-running with the same ID replaces existing grants.

Examples:
  schematic-operator add-profile admin --all
  schematic-operator add-profile reader --grant kernel=KERNEL_READ_ANY
  schematic-operator add-profile custom --all --grant echo=ECHO_ANY`,
	Args: cobra.ExactArgs(1),
	RunE: runAddProfile,
}

func runAddProfile(cmd *cobra.Command, args []string) error {
	dir := resolveConfigDir()
	id := args[0]

	grants := make(map[string][]string)
	if profileAll {
		for svc, rpcs := range allServiceGrants() {
			grants[svc] = rpcs
		}
	}

	for _, g := range profileGrants {
		svc, rpcs, err := parseGrantFlag(g)
		if err != nil {
			return err
		}
		grants[svc] = rpcs
	}

	if len(grants) == 0 {
		return fmt.Errorf("no grants specified — use --all or --grant service=RPC1,RPC2")
	}

	if err := AddProfile(dir, id, grants); err != nil {
		return err
	}

	fmt.Printf("Profile %q added to services/kernel.yaml\n", id)
	for svc, rpcs := range grants {
		fmt.Printf("  %s: %s\n", svc, strings.Join(rpcs, ", "))
	}
	fmt.Printf("\nRun 'schematic-operator generate' to rebuild.\n")
	return nil
}

// --- set-deploy-list ---

var setDeployListCmd = &cobra.Command{
	Use:   "set-deploy-list <path>",
	Short: "Set the deploy list (filter which services are deployed)",
	Long: `Sets the deploy list from a file containing one project path per line.
Only services whose name (last path segment) appears in the file will
be included in Helm output.

Example:
  schematic-operator set-deploy-list /path/to/actually_deploy`,
	Args: cobra.ExactArgs(1),
	RunE: runSetDeployList,
}

func runSetDeployList(cmd *cobra.Command, args []string) error {
	dir := resolveConfigDir()
	srcPath := args[0]

	data, err := os.ReadFile(srcPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", srcPath, err)
	}

	dstPath := filepath.Join(dir, "deploy.list")
	if err := os.MkdirAll(dir, configDirMode); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}
	if err := writeConfigFile(dstPath, data); err != nil {
		return fmt.Errorf("writing deploy.list: %w", err)
	}

	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var names []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "/")
		names = append(names, parts[len(parts)-1])
	}

	fmt.Printf("Deploy list set: %d services\n", len(names))
	for _, n := range names {
		fmt.Printf("  %s\n", n)
	}
	fmt.Printf("\nRun 'schematic-operator generate' to rebuild.\n")
	return nil
}

// --- unset-deploy-list ---

var unsetDeployListCmd = &cobra.Command{
	Use:   "unset-deploy-list",
	Short: "Remove deploy list (deploy all services from the topology)",
	Long:  `Removes the deploy list filter. All services with topology > 0 will be deployed.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		dir := resolveConfigDir()
		path := filepath.Join(dir, "deploy.list")
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("removing deploy.list: %w", err)
		}
		fmt.Printf("Deploy list removed. All topology services will be deployed.\n")
		fmt.Printf("Run 'schematic-operator generate' to rebuild.\n")
		return nil
	},
}

// --- merge ---

var mergeCmd = &cobra.Command{
	Use:   "merge <service> <file>",
	Short: "Deep-merge a YAML file into a service config",
	Long: `Deep-merge a YAML file into services/<service>.yaml.

The source file's values are merged into the existing config using
deep merge semantics: maps are merged recursively, scalars and lists
from the source file override existing values.

Examples:
  schematic-operator merge oauth static/oauth.yaml
  schematic-operator merge kernel overrides/kernel.yaml`,
	Args: cobra.ExactArgs(2),
	RunE: runMerge,
}

func runMerge(cmd *cobra.Command, args []string) error {
	service := args[0]
	srcPath := args[1]

	dir := resolveConfigDir()
	dstPath := filepath.Join(dir, "services", service+".yaml")

	if _, err := os.Stat(dstPath); os.IsNotExist(err) {
		return fmt.Errorf("no services/%s.yaml found in %s — run 'schematic-operator init cluster' first", service, dir)
	}

	srcData, err := os.ReadFile(srcPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", srcPath, err)
	}
	var srcMap map[string]any
	if err := yaml.Unmarshal(srcData, &srcMap); err != nil {
		return fmt.Errorf("parsing %s: %w", srcPath, err)
	}

	dstData, err := os.ReadFile(dstPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", dstPath, err)
	}
	var dstMap map[string]any
	if err := yaml.Unmarshal(dstData, &dstMap); err != nil {
		return fmt.Errorf("parsing %s: %w", dstPath, err)
	}

	deepMerge(dstMap, srcMap)

	outData, err := yaml.Marshal(dstMap)
	if err != nil {
		return fmt.Errorf("marshaling merged config: %w", err)
	}
	if err := writeConfigFile(dstPath, outData); err != nil {
		return fmt.Errorf("writing %s: %w", dstPath, err)
	}

	fmt.Printf("Merged %s into %s\n", srcPath, dstPath)
	return nil
}

// --- add-creds ---

var addCredsCmd = &cobra.Command{
	Use:   "add-creds <name>",
	Short: "Deprecated: service cred_pairs are no longer generated",
	Long: `Service-to-service bootstrap now uses projected Kubernetes service-account
tokens and Delegate.kubernetes_service_accounts matchers. Static service
cred_pairs are no longer generated.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return fmt.Errorf("service cred_pairs are removed; configure Kubernetes service-account matchers instead")
	},
}

// deepMerge recursively merges src into dst. Maps are merged; all other types
// (scalars, lists) from src override dst.
func deepMerge(dst, src map[string]any) {
	for k, srcVal := range src {
		dstVal, exists := dst[k]
		if !exists {
			dst[k] = srcVal
			continue
		}

		srcMap, srcIsMap := srcVal.(map[string]any)
		dstMap, dstIsMap := dstVal.(map[string]any)
		if srcIsMap && dstIsMap {
			deepMerge(dstMap, srcMap)
		} else {
			dst[k] = srcVal
		}
	}
}
