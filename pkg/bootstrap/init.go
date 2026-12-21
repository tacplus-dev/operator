package bootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	dpv1 "github.com/tacplus-dev/deploymentproxy/api/v1"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrlcfg "sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/tacplus-dev/operator/pkg/deployment"
	"github.com/tacplus-dev/operator/pkg/helm"
	"github.com/tacplus-dev/operator/pkg/reconciler"
	"github.com/tacplus-dev/operator/pkg/upgrade"
	loggerchassis "github.com/tacplus-dev/operator/tacplus/chassis/logger"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	grpcconfig_pb "github.com/tacplus-dev/operator/tacplus/types/sys/grpcconfig"
)

// --- run (default) ---

func runOperator(cmd *cobra.Command, args []string) error {
	// Through the chassis, not straight from zap: it wraps the sink in a redactor
	// so a credential cannot reach the log through a structured FIELD. This path
	// runs `operator run`, which reconciles a cluster holding the bootstrap crypto,
	// and the same bypass was found in kmaker and letsencrypt by the same sweep.
	log, err := loggerchassis.InstallFromConfig(nil)
	if err != nil {
		return fmt.Errorf("init logger: %w", err)
	}
	defer log.Sync() //nolint:errcheck

	dir := resolveConfigDir()
	var operatorNS string
	if uniConfigSource == "" {
		operatorNS = os.Getenv("POD_NAMESPACE")
	}
	var get secretGetter
	var secretData []byte
	// Only the legacy chart supplies POD_NAMESPACE to select the API path.
	if operatorNS != "" {
		restCfg, err := rest.InClusterConfig()
		if err != nil {
			return fmt.Errorf("reading the uni-config Secret needs the in-cluster API: %w", err)
		}
		get, err = newSecretGetter(restCfg)
		if err != nil {
			return fmt.Errorf("creating uni-config Secret client: %w", err)
		}
		// A stalled API server must not hold the operator in startup indefinitely.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		dir, secretData, err = useUniConfigSecret(ctx, get, operatorNS, dir, filepath.Join(os.TempDir(), "uni-config"), log)
		cancel()
		if err != nil {
			return err
		}
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		return err
	}

	if err := ValidateConfig(cfg); err != nil {
		return err
	}

	if cfg.GetRuntimeMemory() == nil {
		log.Warn("runtime_memory is absent, workloads will use runtime defaults without fleet memory tuning")
	}
	switch cfg.GetMode() {
	case protoOperator.OperatorMode_GENERATE_ONLY:
		return runGenerate(dir, cfg, log)

	default: // IN_CLUSTER
		if operatorNS == "" {
			operatorNS, err = operatorNamespace(serviceAccountNamespaceFile, inClusterStartup(cmd))
			if err != nil {
				return err
			}
		}
		return runInCluster(dir, cfg, log, operatorNS, get, secretData, inClusterStartup(cmd))
	}
}

func runInCluster(dir string, cfg *protoOperator.Config, log *zap.Logger, operatorNS string, get secretGetter, secretData []byte, inPod bool) error {
	log.Info("starting in-cluster operator", zap.String("config_dir", dir))

	restCfg, err := ctrlcfg.GetConfig()
	if err != nil {
		return fmt.Errorf("getting kubeconfig: %w", err)
	}

	// tac-<deployment> in deployment mode, where the operator itself runs too.
	targetNS := deployment.PlatformNamespace(cfg)

	// The manager's client reads and writes deploymentproxy's TenantNamespace
	// objects beside the built-in types.
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return fmt.Errorf("registering kubernetes types: %w", err)
	}
	if err := dpv1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("registering deploymentproxy types: %w", err)
	}

	mgr, err := manager.New(restCfg, managerOptions(scheme, operatorNS, targetNS))
	if err != nil {
		return fmt.Errorf("creating manager: %w", err)
	}

	// Kernel's tenant records come from the generated kernel.TenantDirectoryState
	// client, brought up in the background (startKernelConfigState). Until it
	// is, the provider renders operator.yaml's tenants only; so it does, and
	// says so, when kernel refuses the operator the read (Records).
	directory := startKernelConfigState(dir, grpcconfig_pb.BootstrapConfigPath, log)
	provider := newServiceConfigProvider(dir, directory.Records, true)
	pollInterval := upgrade.PollInterval
	if cfg.Dev {
		pollInterval = upgrade.DevPollInterval
	}
	checker := upgrade.New(
		CurrentMajorMinor(),
		CurrentSeries(),
		CurrentProtoPatch(),
		CurrentBranch(),
		0,       // localPatch=0 → auto-resolve latest
		Version, // fallbackTag: operator's own version, used when resolution fails
		upgrade.AllServices(),
		mgr.GetClient(),
		operatorNS,
		log,
		pollInterval,
	)
	tenantOwned, err := TenantOwnedServices()
	if err != nil {
		return fmt.Errorf("reading tenant-owned services from registry: %w", err)
	}
	pinnedTenant, err := PinnedTenantServices()
	if err != nil {
		return fmt.Errorf("reading pinned-tenant services from registry: %w", err)
	}
	rec := reconciler.New(cfg, provider, checker, mgr, log, operatorNS, CurrentSeries(), CurrentMajorMinor(), tenantOwned, pinnedTenant)

	rec.TenantChanges = directory.changed
	rec.ServiceSecrets, err = expandedServiceSecrets(dir, cfg)
	if err != nil {
		return err
	}

	// Register as a managed runnable so the manager starts it AFTER the k8s
	// cache is ready. This prevents the "cache is not started" error when
	// Resolve() tries to read the gitlab-registry secret on startup.
	if err := mgr.Add(rec); err != nil {
		return fmt.Errorf("registering reconciler: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var changed <-chan struct{}
	if secretData != nil {
		changed = watchUniConfigSecret(ctx, get, operatorNS, secretData, 30*time.Second)
	} else if uniConfigSource != "" && uniConfigSource != "-" {
		changed = watchFile(ctx, uniConfigSource, loadedUniConfig, 30*time.Second, log, inPod)
	}
	if changed != nil {
		go func() {
			select {
			case <-changed:
				if secretData != nil {
					log.Info("the uni-config Secret changed; restarting to apply it")
				}
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	return mgr.Start(ctx)
}

// watchFile signals only a changed document that passes the startup checks.
func watchFile(ctx context.Context, p string, loaded []byte, interval time.Duration, log *zap.Logger, inPod bool) <-chan struct{} {
	changed := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		var lastRejected [sha256.Size]byte
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if data, err := os.ReadFile(p); err == nil && !bytes.Equal(data, loaded) {
					if err := validateUniConfigStartup(data, inPod); err != nil {
						// Validation errors may quote the document. Retry next poll
						// in case a local failure was temporary, without log spam.
						if digest := sha256.Sum256(data); digest != lastRejected {
							log.Warn("uni-config update failed validation, keeping the active configuration")
							lastRejected = digest
						}
						continue
					}
					close(changed)
					return
				}
			}
		}
	}()
	return changed
}

func runGenerate(dir string, cfg *protoOperator.Config, log *zap.Logger) error {
	topo := cfg.GetTopology()
	if topo == nil || topo.GatewayNodes == 0 {
		return fmt.Errorf("topology.gateway_nodes must be set in GENERATE_ONLY mode")
	}

	tenantOwned, err := TenantOwnedServices()
	if err != nil {
		return fmt.Errorf("reading tenant-owned services from registry: %w", err)
	}
	pinnedTenant, err := PinnedTenantServices()
	if err != nil {
		return fmt.Errorf("reading pinned-tenant services from registry: %w", err)
	}
	g := helm.New(CurrentSeries(), CurrentMajorMinor(), nil, tenantOwned, pinnedTenant)
	// Chart-only runs may have no Kernel source. If supplied, use the same
	// binding and member port as the deployment path.
	if _, err := os.Lstat(filepath.Join(dir, "services", "kernel.yaml")); !os.IsNotExist(err) {
		kernel, err := BuildKernelConfigProto(dir)
		if err != nil {
			return err
		}
		g = g.WithKernelConfig(kernel)
	}
	inputs, err := expandedServiceSecrets(dir, cfg)
	if err != nil {
		return err
	}
	charts, err := g.WithServiceSecrets(inputs).Generate(cfg, 0, false)
	if err != nil {
		return err
	}

	outDir := cfg.OutputDir
	if outDir == "" {
		outDir = "charts"
	}

	if err := g.WriteToDisk(charts, outDir); err != nil {
		return err
	}

	log.Info("charts written", zap.String("dir", outDir), zap.Int("files", len(charts.Files)))
	fmt.Printf("Generated %d chart files → %s/schematic/\n", len(charts.Files), outDir)
	return nil
}

// --- init ---

var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Initialize operator configuration",
}

// --- init ca ---

var initCACmd = &cobra.Command{
	Use:   "ca",
	Short: "Generate root CA → crypto.yaml",
	Long: `Generate a root CA and write it to crypto.yaml in the config directory.

Idempotent: skips if a root CA already exists in crypto.yaml.

Example:
  schematic-operator init ca
  schematic-operator init ca -c /path/to/config`,
	RunE: runInitCA,
}

func runInitCA(cmd *cobra.Command, args []string) error {
	dir := resolveConfigDir()

	if err := os.MkdirAll(dir, configDirMode); err != nil {
		return fmt.Errorf("creating config dir: %w", err)
	}

	cfg, err := LoadConfig(dir)
	if err != nil {
		return err
	}

	if cfg.Pki != nil && cfg.Pki.RootCa != nil && len(cfg.Pki.RootCa.Chain) > 0 {
		fmt.Printf("Root CA already exists in %s/crypto.yaml\n", dir)
		return nil
	}

	if _, _, err := GenerateRootCA(cfg); err != nil {
		return fmt.Errorf("generating root CA: %w", err)
	}

	if err := SaveCrypto(dir, cfg); err != nil {
		return err
	}

	caPEM, err := RootCACertPEM(cfg)
	if err != nil {
		return err
	}
	if err := writeConfigFile(filepath.Join(dir, "ca.pem"), caPEM); err != nil {
		return fmt.Errorf("writing ca.pem: %w", err)
	}

	fmt.Printf("Root CA created: %s/\n", dir)
	fmt.Printf("  crypto.yaml   root CA certificate + private key\n")
	fmt.Printf("  ca.pem        PEM-encoded root CA certificate (add to host trust)\n")
	return nil
}

// --- init cluster ---

var (
	initClusterFQDN string
	initClusterPort int
	initClusterCA   string
	initClusterType string
	initClusterGW   int
	initClusterDev  bool
)

var initClusterCmd = &cobra.Command{
	Use:   "cluster",
	Short: "Initialize cluster PKI and operator.yaml",
	Long: `Generate cluster PKI material and write operator.yaml.

Requires a root CA (from 'schematic-operator init ca' or an existing crypto.yaml).

Flags:
  --ca       Path to crypto.yaml containing the root CA (required if not in config dir).
  --fqdn     Public cluster FQDN (e.g. api.example.com). Required.
  --port     Gateway HTTPS port. Default 443.
  --type     Topology preset: small (default), medium, large.
  --gateways Number of gateway replicas (0 = auto from node count in IN_CLUSTER mode).

Example:
  schematic-operator init cluster --ca ../ca/crypto.yaml --fqdn api.example.com
  schematic-operator init cluster --ca ../ca/crypto.yaml --fqdn api.example.com --type medium --gateways 3`,
	RunE: runInitCluster,
}

func init() {
	initClusterCmd.Flags().StringVar(&initClusterFQDN, "fqdn", "", "public cluster FQDN (required)")
	initClusterCmd.Flags().IntVar(&initClusterPort, "port", 443, "gateway HTTPS port")
	initClusterCmd.Flags().StringVar(&initClusterCA, "ca", "", "path to root CA crypto.yaml")
	initClusterCmd.Flags().StringVar(&initClusterType, "type", "small", "topology preset: small, medium, large")
	initClusterCmd.Flags().IntVar(&initClusterGW, "gateways", 0, "gateway replicas (0 = auto from node count)")
	initClusterCmd.Flags().BoolVar(&initClusterDev, "dev", false, "enable dev mode (imagePullPolicy: Always, faster polling)")
}

func runInitCluster(cmd *cobra.Command, args []string) error {
	if initClusterFQDN == "" {
		return fmt.Errorf("--fqdn is required")
	}

	dir := resolveConfigDir()

	if err := os.MkdirAll(dir, configDirMode); err != nil {
		return fmt.Errorf("creating config dir: %w", err)
	}

	cfg, err := LoadConfig(dir)
	if err != nil {
		return err
	}

	// Load root CA from external file if provided.
	if initClusterCA != "" {
		caDir := initClusterCA
		// If the path is a file, use its directory.
		if fi, err := os.Stat(initClusterCA); err == nil && !fi.IsDir() {
			caDir = filepath.Dir(initClusterCA)
		}
		caCfg, err := LoadConfig(caDir)
		if err != nil {
			return fmt.Errorf("reading CA config: %w", err)
		}
		if caCfg.Pki == nil || caCfg.Pki.RootCa == nil {
			return fmt.Errorf("no root_ca found in %s", initClusterCA)
		}
		if cfg.Pki == nil {
			cfg.Pki = &protoOperator.PKI{}
		}
		cfg.Pki.RootCa = caCfg.Pki.RootCa
	}

	if cfg.Pki == nil || cfg.Pki.RootCa == nil {
		return fmt.Errorf("no root CA found — run 'schematic-operator init ca' first or provide --ca")
	}

	cfg.Fqdn = initClusterFQDN
	cfg.Port = int32(initClusterPort)
	cfg.Dev = initClusterDev
	ApplyTopologyPreset(cfg, initClusterType)
	if initClusterGW > 0 {
		cfg.Topology.GatewayNodes = int32(initClusterGW)
	}
	topo := cfg.Topology

	// Generate cluster PKI.
	nodeCount := int(topo.KernelNodes)
	if nodeCount == 0 {
		nodeCount = 1
	}
	if err := GenerateCrypto(cfg, nodeCount, 0, initClusterFQDN, "local.dev"); err != nil {
		return fmt.Errorf("generating cluster PKI: %w", err)
	}

	// Generate gateway external TLS cert (CERT_CHAIN mode, signed by cluster CA).
	if _, err := EnsureGatewayExternalTLS(cfg, initClusterFQDN); err != nil {
		return fmt.Errorf("generating gateway external TLS: %w", err)
	}

	// Write services/ — idempotent per file (skips existing files). The
	// console sends its origin + "/" as the OAuth callback_url.
	fmt.Println("Writing services/...")
	if err := WriteServices(dir, Issuer(cfg)+"/"); err != nil {
		return err
	}

	if err := SaveSettings(dir, cfg); err != nil {
		return err
	}
	if err := SaveCrypto(dir, cfg); err != nil {
		return err
	}

	// Ensure kernel.yaml has delegates for all deployed services.
	if err := EnsureServiceDelegates(dir, cfg); err != nil {
		return fmt.Errorf("ensuring service delegates: %w", err)
	}

	// Write ca.pem for host trust.
	caPEM, err := RootCACertPEM(cfg)
	if err != nil {
		return err
	}
	if err := writeConfigFile(filepath.Join(dir, "ca.pem"), caPEM); err != nil {
		return fmt.Errorf("writing ca.pem: %w", err)
	}

	opt := cfg.GetOptionalServices()

	oauthStatus := "disabled"
	if opt.GetOauth() {
		oauthStatus = "enabled"
	}

	fmt.Printf("\nCluster initialized: %s/\n", dir)
	fmt.Printf("  fqdn:       %s\n", cfg.Fqdn)
	fmt.Printf("  issuer:     %s\n", Issuer(cfg))
	fmt.Printf("  port:       %d\n", cfg.Port)
	fmt.Printf("  kernel:     %d\n", topo.KernelNodes)
	fmt.Printf("  gateway:    %d (0 = auto from node count)\n", topo.GatewayNodes)
	fmt.Printf("  eventbus:   %d\n", topo.EventbusNodes)
	fmt.Printf("  oauth:  %s\n", oauthStatus)
	fmt.Printf("  opa:   %d\n", topo.OpaNodes)
	fmt.Printf("  stratum:    %d member(s) per tenant\n", helm.StratumMembers(cfg))
	fmt.Printf("  services/   editable service configs\n")
	fmt.Printf("  ca.pem      CA cert for host trust\n")
	fmt.Printf("\nEdit services/*.yaml, then run:\n")
	fmt.Printf("  schematic-operator generate\n")
	return nil
}

// serviceAccountNamespaceFile is where Kubernetes mounts the pod's namespace
// with its service account token (the chart's kubernetes-api-token volume).
const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// operatorNamespace reads the operator's own namespace from the service
// account mount at p: the pod carries no POD_NAMESPACE variable (#17).
// Preserve the historical fallback only when running outside a pod.
func operatorNamespace(p string, inPod bool) (string, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		if !inPod && os.IsNotExist(err) {
			return "schematic-operator", nil
		}
		return "", fmt.Errorf("reading operator namespace: %w", err)
	}
	ns := strings.TrimSpace(string(data))
	if ns == "" {
		return "", fmt.Errorf("operator namespace file %s is empty", p)
	}
	return ns, nil
}
