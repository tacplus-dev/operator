package bootstrap

import (
	"fmt"

	"github.com/spf13/cobra"
	"helm.sh/helm/v3/pkg/action"
	helmchart "helm.sh/helm/v3/pkg/chart"
	helmloader "helm.sh/helm/v3/pkg/chart/loader"
	helmdriver "helm.sh/helm/v3/pkg/storage/driver"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tacplus-dev/operator/pkg/deployment"
	"github.com/tacplus-dev/operator/pkg/helm"
	"github.com/tacplus-dev/operator/pkg/reconciler"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// --- generate ---

var (
	generateOutputDir string
	generateGateways  int
)

var generateCmd = &cobra.Command{
	Use:   "generate",
	Short: "Generate Helm charts to disk",
	Long: `Generate the schematic Helm chart for the configured cluster and write it to disk.

Does not require or communicate with a Kubernetes cluster. Use this to produce
charts for GitOps workflows or for inspection before applying.

The --gateways flag overrides topology.gateway_nodes for this run only.

Examples:
  schematic-operator generate
  schematic-operator generate --output ./release/charts
  schematic-operator generate --gateways 3`,
	RunE: runGenerateCmd,
}

func init() {
	generateCmd.Flags().StringVarP(&generateOutputDir, "output", "o", "", "output directory (default: operator.yaml output_dir or 'charts')")
	generateCmd.Flags().IntVar(&generateGateways, "gateways", 0, "override gateway replica count for this run")
}

func runGenerateCmd(cmd *cobra.Command, args []string) error {
	dir := resolveConfigDir()

	cfg, err := LoadConfig(dir)
	if err != nil {
		return err
	}
	if err := ValidateConfig(cfg); err != nil {
		return err
	}

	if generateGateways > 0 {
		if cfg.Topology == nil {
			cfg.Topology = &protoOperator.Topology{}
		}
		cfg.Topology.GatewayNodes = int32(generateGateways)
	}

	if cfg.Topology == nil || cfg.Topology.GatewayNodes == 0 {
		return fmt.Errorf("gateway_nodes must be set — use --gateways or set topology.gateway_nodes in operator.yaml")
	}

	// Ensure kernel.yaml has delegates for all deployed services.
	if err := EnsureServiceDelegates(dir, cfg); err != nil {
		return fmt.Errorf("ensuring service delegates: %w", err)
	}

	// Write rendered per-service configs to configs/ directory.
	dc, err := buildDeployConfigs(dir, nil, nil, nil, int32(generateGateways))
	if err != nil {
		return fmt.Errorf("writing service configs: %w", err)
	}
	if err := writeConfigOutput(dir, dc); err != nil {
		return fmt.Errorf("writing service configs: %w", err)
	}

	outDir := generateOutputDir
	if outDir == "" {
		outDir = cfg.OutputDir
	}
	if outDir == "" {
		outDir = "charts"
	}

	tenantOwned, err := TenantOwnedServices()
	if err != nil {
		return fmt.Errorf("reading tenant-owned services from registry: %w", err)
	}
	pinnedTenant, err := PinnedTenantServices()
	if err != nil {
		return fmt.Errorf("reading pinned-tenant services from registry: %w", err)
	}
	inputs, err := expandedServiceSecrets(dir, cfg)
	if err != nil {
		return err
	}
	g := helm.New(CurrentSeries(), CurrentMajorMinor(), nil, tenantOwned, pinnedTenant).WithKernelConfig(dc.Kernel)
	charts, err := g.WithServiceSecrets(inputs).Generate(cfg, 0, false)
	if err != nil {
		return err
	}
	if err := g.WriteToDisk(charts, outDir); err != nil {
		return err
	}

	fmt.Printf("Generated %d chart files → %s/schematic/\n", len(charts.Files), outDir)
	return nil
}

// --- apply ---

var (
	applyGateways   int
	applyDryRun     bool
	applyBundleFile string
)

var applyCmd = &cobra.Command{
	Use:   "apply",
	Short: "Generate charts and apply to the current Kubernetes context (one-shot)",
	Long: `Generate the schematic Helm chart and apply it to the current Kubernetes cluster.
Unlike the in-cluster reconciler, this runs once and exits.

With --bundle, reads a pre-built bundle file instead of the config directory.
The bundle embeds all rendered service configs — no config directory needed.

Examples:
  schematic-operator apply
  schematic-operator apply --bundle schematic-bundle.yaml
  schematic-operator apply --gateways 3
  schematic-operator apply --dry-run`,
	RunE: runApply,
}

func init() {
	applyCmd.Flags().IntVar(&applyGateways, "gateways", 0, "override gateway replica count")
	applyCmd.Flags().BoolVar(&applyDryRun, "dry-run", false, "print manifests without applying")
	applyCmd.Flags().StringVar(&applyBundleFile, "bundle", "", "deploy from a pre-built bundle file")
}

func runApply(cmd *cobra.Command, args []string) error {
	var cfg *protoOperator.Config
	var svcValues map[string]interface{}
	var kernel *protoKernel.Config
	var inputs helm.ServiceSecrets

	if applyBundleFile != "" {
		b, err := LoadBundle(applyBundleFile)
		if err != nil {
			return err
		}
		cfg, err = BundleConfig(b)
		if err != nil {
			return err
		}
		svcValues = BundleServiceValues(b)
		kernel, err = BundleKernelConfig(b)
		if err != nil {
			return err
		}
	} else {
		dir := resolveConfigDir()
		var err error
		cfg, err = LoadConfig(dir)
		if err != nil {
			return err
		}
		if err := ValidateConfig(cfg); err != nil {
			return err
		}
		// Ensure kernel.yaml has delegates for all deployed services before
		// building deploy configs — otherwise a service added since the last
		// 'generate'/'init cluster' run has no delegate and crash-loops on
		// token exchange ("no delegate authorizes ... service account").
		if err := EnsureServiceDelegates(dir, cfg); err != nil {
			return fmt.Errorf("ensuring service delegates: %w", err)
		}
		dc, err := buildDeployConfigs(dir, nil, nil, nil, int32(applyGateways))
		if err != nil {
			return fmt.Errorf("building deploy configs: %w", err)
		}
		svcValues = ServiceConfigValues(dc)
		kernel = dc.Kernel
		inputs, err = expandedServiceSecrets(dir, cfg)
		if err != nil {
			return err
		}
	}

	if applyGateways > 0 {
		if cfg.Topology == nil {
			cfg.Topology = &protoOperator.Topology{}
		}
		cfg.Topology.GatewayNodes = int32(applyGateways)
	}

	ns := deployment.PlatformNamespace(cfg)

	tenantOwned, err := TenantOwnedServices()
	if err != nil {
		return fmt.Errorf("reading tenant-owned services from registry: %w", err)
	}
	pinnedTenant, err := PinnedTenantServices()
	if err != nil {
		return fmt.Errorf("reading pinned-tenant services from registry: %w", err)
	}
	g := helm.New(CurrentSeries(), CurrentMajorMinor(), nil, tenantOwned, pinnedTenant).WithKernelConfig(kernel)
	charts, err := g.WithServiceSecrets(inputs).Generate(cfg, 0, false)
	if err != nil {
		return err
	}
	if err := checkPodConfigs(g, cfg, svcValues); err != nil {
		return err
	}

	if applyDryRun {
		buffered := make([]*helmloader.BufferedFile, 0, len(charts.Files))
		for name, data := range charts.Files {
			buffered = append(buffered, &helmloader.BufferedFile{
				Name: name,
				Data: data,
			})
		}
		ch, err := helmloader.LoadFiles(buffered)
		if err != nil {
			return fmt.Errorf("loading helm chart for dry-run: %w", err)
		}
		if svcValues == nil {
			svcValues = map[string]interface{}{}
		}
		install := action.NewInstall(new(action.Configuration))
		install.ReleaseName = "schematic"
		install.Namespace = ns
		install.DryRun = true
		install.ClientOnly = true
		rel, err := install.Run(ch, svcValues)
		if err != nil {
			return fmt.Errorf("helm dry-run: %w", err)
		}
		fmt.Print(rel.Manifest)
		return nil
	}

	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	restCfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		loadingRules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return fmt.Errorf("loading kubeconfig: %w", err)
	}

	getter := &cliGetter{cfg: restCfg, namespace: ns}

	actionCfg := new(action.Configuration)
	if err := actionCfg.Init(getter, ns, "secret", func(format string, v ...interface{}) {
		fmt.Printf(format+"\n", v...)
	}); err != nil {
		return fmt.Errorf("initialising helm action config: %w", err)
	}

	buffered := make([]*helmloader.BufferedFile, 0, len(charts.Files))
	for name, data := range charts.Files {
		buffered = append(buffered, &helmloader.BufferedFile{
			Name: name,
			Data: data,
		})
	}

	ch, err := helmloader.LoadFiles(buffered)
	if err != nil {
		return fmt.Errorf("loading helm chart from memory: %w", err)
	}

	createNamespace := cfg.GetDeployment() == ""
	return applyCLIRelease(actionCfg, ch, ns, createNamespace, len(charts.Files), svcValues, func(fresh bool) error {
		if len(inputs) == 0 {
			return nil
		}
		c, err := client.New(restCfg, client.Options{})
		if err != nil {
			return fmt.Errorf("creating service Secret client: %w", err)
		}
		return reconciler.SyncServiceSecrets(cmd.Context(), c, c, ns, inputs, fresh && createNamespace)
	})
}

func applyCLIRelease(actionCfg *action.Configuration, ch *helmchart.Chart, ns string, createNamespace bool, files int, svcValues map[string]interface{}, syncInputs func(bool) error) error {
	if err := actionCfg.KubeClient.IsReachable(); err != nil {
		return fmt.Errorf("querying helm release history: %w", err)
	}
	// Refuse a different owner or release line before any namespace or Secret write.
	previous, err := reconciler.LatestOrdinaryRelease(actionCfg, ch)
	fresh := err == helmdriver.ErrReleaseNotFound
	if err != nil && !fresh {
		return fmt.Errorf("querying helm release history: %w", err)
	}
	if err := syncInputs(fresh); err != nil {
		return err
	}
	// A recheck detects a competing revision during input sync. The caller
	// must still serialize writers through the Helm operation.
	current, err := reconciler.LatestOrdinaryRelease(actionCfg, ch)
	if err != nil && err != helmdriver.ErrReleaseNotFound {
		return fmt.Errorf("rechecking helm release history: %w", err)
	}
	if fresh != (err == helmdriver.ErrReleaseNotFound) || (!fresh && current.Version != previous.Version) {
		return fmt.Errorf("helm release changed during service input sync")
	}
	if fresh {
		relName, err := cliHelmInstall(actionCfg, ch, ns, createNamespace, svcValues)
		if err != nil {
			return err
		}
		fmt.Printf("Installed release %q (%d chart files)\n", relName, files)
	} else {
		relName, err := cliHelmUpgrade(actionCfg, ch, svcValues)
		if err != nil {
			return err
		}
		fmt.Printf("Upgraded release %q (%d chart files)\n", relName, files)
	}

	return nil
}

// cliGetter implements action.RESTClientGetter using a rest.Config loaded from
// the local kubeconfig (or in-cluster environment).
type cliGetter struct {
	cfg       *rest.Config
	namespace string
}

func (g *cliGetter) ToRawKubeConfigLoader() clientcmd.ClientConfig {
	cfg := clientcmdapi.NewConfig()
	cluster := &clientcmdapi.Cluster{
		Server:                   g.cfg.Host,
		CertificateAuthorityData: g.cfg.TLSClientConfig.CAData,
		InsecureSkipTLSVerify:    g.cfg.TLSClientConfig.Insecure,
	}
	cfg.Clusters["cluster"] = cluster
	authInfo := &clientcmdapi.AuthInfo{
		Token:                 g.cfg.BearerToken,
		ClientCertificateData: g.cfg.TLSClientConfig.CertData,
		ClientKeyData:         g.cfg.TLSClientConfig.KeyData,
	}
	cfg.AuthInfos["user"] = authInfo
	cfg.Contexts["ctx"] = &clientcmdapi.Context{Cluster: "cluster", AuthInfo: "user", Namespace: g.namespace}
	cfg.CurrentContext = "ctx"
	return clientcmd.NewDefaultClientConfig(*cfg, &clientcmd.ConfigOverrides{})
}

func (g *cliGetter) ToDiscoveryClient() (discovery.CachedDiscoveryInterface, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(rest.CopyConfig(g.cfg))
	if err != nil {
		return nil, err
	}
	return memory.NewMemCacheClient(dc), nil
}

func (g *cliGetter) ToRESTMapper() (apimeta.RESTMapper, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(g.cfg)
	if err != nil {
		return nil, err
	}
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(dc))
	return mapper, nil
}

func (g *cliGetter) ToRESTConfig() (*rest.Config, error) {
	return rest.CopyConfig(g.cfg), nil
}

// createNamespace is false for a deployment: the top pipeline creates
// tac-<deployment>, and the deployment may create no namespace (#3).
func cliHelmInstall(cfg *action.Configuration, ch *helmchart.Chart, ns string, createNamespace bool, vals map[string]interface{}) (string, error) {
	install := action.NewInstall(cfg)
	install.ReleaseName = "schematic"
	install.Namespace = ns
	install.CreateNamespace = createNamespace
	install.Wait = false

	if vals == nil {
		vals = map[string]interface{}{}
	}
	rel, err := install.Run(ch, vals)
	if err != nil {
		return "", fmt.Errorf("helm install: %w", err)
	}
	return rel.Name, nil
}

func cliHelmUpgrade(cfg *action.Configuration, ch *helmchart.Chart, vals map[string]interface{}) (string, error) {
	upgrade := action.NewUpgrade(cfg)
	upgrade.Wait = false

	if vals == nil {
		vals = map[string]interface{}{}
	}
	rel, err := upgrade.Run("schematic", ch, vals)
	if err != nil {
		return "", fmt.Errorf("helm upgrade: %w", err)
	}
	return rel.Name, nil
}

// --- set-version ---

var setVersionCmd = &cobra.Command{
	Use:   "set-version <service-version>",
	Short: "Update the service_version in operator.yaml (e.g. v1.2.x-dev, v1.2.11)",
	Args:  cobra.ExactArgs(1),
	RunE:  runSetVersion,
}

func runSetVersion(cmd *cobra.Command, args []string) error {
	return fmt.Errorf("set-version is deprecated — use 'set-patch' and 'set-dev' instead")
}

// --- set-mode ---

var setModeCmd = &cobra.Command{
	Use:   "set-mode <in-cluster|generate-only>",
	Short: "Switch operator mode in operator.yaml",
	Args:  cobra.ExactArgs(1),
	RunE:  runSetMode,
}

func runSetMode(cmd *cobra.Command, args []string) error {
	dir := resolveConfigDir()
	cfg, err := LoadConfig(dir)
	if err != nil {
		return err
	}

	switch args[0] {
	case "in-cluster":
		cfg.Mode = protoOperator.OperatorMode_IN_CLUSTER
	case "generate-only":
		cfg.Mode = protoOperator.OperatorMode_GENERATE_ONLY
	default:
		return fmt.Errorf("unknown mode %q — must be 'in-cluster' or 'generate-only'", args[0])
	}

	if err := SaveSettings(dir, cfg); err != nil {
		return err
	}
	fmt.Printf("Mode set: %s\n", args[0])
	return nil
}

// --- helpers ---

func resolveConfigDirAuto() string {
	return ResolveConfigDirSmart()
}

// checkPodConfigs refuses values that hold no bootstrap for a pod the chart
// renders for cfg (helm.Generator.BootstrapPods): a bundle built for fewer
// gateways than --gateways asks for, say. Each pod's bootstrap is its own, so
// another's cannot stand in, and an empty one is a startup crash.
func checkPodConfigs(g *helm.Generator, cfg *protoOperator.Config, values map[string]interface{}) error {
	var missing []string
	for _, pod := range g.BootstrapPods(cfg) {
		entry, _ := values[pod.ConfigKey].(map[string]interface{})
		if s, _ := entry["config"].(string); s == "" {
			missing = append(missing, pod.ConfigKey)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("no bootstrap for %v, which the chart renders: build the bundle for this topology (gateways included)", missing)
	}
	return nil
}
