// Package reconciler implements the in-cluster operator reconciliation loop.
//
// When mode = IN_CLUSTER, the reconciler:
//  1. Watches the Kubernetes node count (schedulable worker nodes).
//  2. On node count change or periodic tick, regenerates the schematic Helm chart.
//  3. Applies the chart to the cluster via Helm install/upgrade.
//
// Image selection uses the new versioning scheme:
//
//	v{MAJOR}.{MINOR}.{PROTO_PATCH}-{BRANCH}.{LOCAL_PATCH}
//
// The upgrade.Checker resolves the latest LOCAL_PATCH per service and signals
// this reconciler when newer versions are available. The reconciler performs a
// self-upgrade if the operator itself has a newer LOCAL_PATCH, then reconciles
// all services.
//
// The reconciler uses controller-runtime for lifecycle management and
// leader election, ensuring only one operator replica is active at a time.
package reconciler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"helm.sh/helm/v3/pkg/action"
	helmchart "helm.sh/helm/v3/pkg/chart"
	helmloader "helm.sh/helm/v3/pkg/chart/loader"
	helmrelease "helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/releaseutil"
	helmdriver "helm.sh/helm/v3/pkg/storage/driver"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/tacplus-dev/operator/pkg/deployment"
	"github.com/tacplus-dev/operator/pkg/helm"
	"github.com/tacplus-dev/operator/pkg/upgrade"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// ReconcileInterval is how often the reconciler re-checks cluster state
// even when no watch events fire.
const ReconcileInterval = 30 * time.Second

// StalePendingReleaseAge is the minimum age before the reconciler treats a
// pending Helm release as abandoned by a crashed or replaced operator.
const StalePendingReleaseAge = 5 * time.Minute

const releaseName = "schematic"

// Helm stamps these release annotations on every resource it installs or
// upgrades, and they are what Helm itself uses to decide a resource belongs to
// a release. The chart's managed-by label is no such marker: the same step
// overwrites it with "Helm".
const (
	helmReleaseNameAnnotation      = "meta.helm.sh/release-name"
	helmReleaseNamespaceAnnotation = "meta.helm.sh/release-namespace"
)

// DefaultNamespace is the namespace the fleet is deployed into when
// operator.yaml sets neither a deployment nor a namespace.
const DefaultNamespace = deployment.LegacyNamespace

// ServiceConfigs is one reconcile's worth of generated configuration.
type ServiceConfigs struct {
	// Values are the per-service Helm values (map of service name →
	// {"config": yaml-string}). Nil means "no overrides — use chart defaults".
	Values map[string]interface{}
	// Tenants are the tenants kernel's ConfigState records that operator.yaml
	// does not list. The chart renders their tenant-owned instances exactly as
	// it renders operator.yaml's own tenants'.
	Tenants []string
	// RefusedTenants explains the record tenants left out of Tenants because
	// approve-tenant would refuse them too (say, a name that makes an invalid
	// Kubernetes object name); nil when none were.
	RefusedTenants error
	// TenantIds is the tid by tenant name of the record tenants in Tenants,
	// from kernel's records.
	TenantIds map[string]string
	// TenantsComplete reports that kernel's records were read this pass, so
	// Tenants holds every record tenant. Until it is set the reconciler
	// deletes no tenant namespace: a tenant missing from Tenants may be one
	// whose record has not been read yet, and deleting its namespace would
	// delete its data.
	TenantsComplete bool
	// ActiveOnly excludes suspended tenants. Absence from such a directory
	// cannot authorize deletion of a namespace or its persistent data.
	ActiveOnly bool
	// A missing or refused directory allows bootstrap-only upgrades when
	// the chart still covers every retained tenant. It never authorizes pruning.
	RecordsRefused error
	// Kernel is the kernel Config the chart's kernel runs with; nil means
	// kernel's defaults (helm.Generator.WithKernelConfig).
	Kernel *protoKernel.Config
}

// ServiceConfigProvider returns the generated configuration on each reconcile.
// It is called once per reconcile loop iteration. Returning nil, nil means
// "no overrides — use chart defaults". gateways is the number of gateway
// replicas the chart renders (helm.GatewayReplicas): every pod's bootstrap is
// its own (helm.Generator.BootstrapPods), so there is one for each.
type ServiceConfigProvider func(gateways int32) (*ServiceConfigs, error)

// Reconciler manages the schematic Helm release inside the cluster.
type Reconciler struct {
	// TenantChanges wakes the existing loop on a kernel directory update.
	TenantChanges <-chan struct{}
	// ServiceSecrets is populated only when startup loaded a fleet UniConfig.
	ServiceSecrets helm.ServiceSecrets
	cfg            *protoOperator.Config
	configProvider ServiceConfigProvider
	checker        *upgrade.Checker
	generator      *helm.Generator
	client         client.Client
	// apiReader reads straight from the API server, for the one cluster-scoped
	// object read here (a PVC's StorageClass) and for the tenant namespaces
	// (kept claims, stuck Stratum pods, #61). The manager's cache is confined
	// to the operator's namespaces and a deployment's operator holds no
	// cluster-wide rights: a cached Get of a StorageClass starts an informer
	// that can never list, and waits on it for good. Nil in tests that read
	// through client.
	apiReader   client.Reader
	log         *zap.Logger
	restCfg     *rest.Config
	mapper      apimeta.RESTMapper
	operatorNS  string
	series      string // image series from operator binary, e.g. "1-2"
	versionLock string // MAJOR.MINOR from operator binary, e.g. "1.2"

	// tenantNamespaceTimeout and tenantNamespacePoll bound the wait for
	// deploymentproxy's tenant namespaces; zero means
	// TenantNamespaceReadyTimeout and tenantNamespacePollInterval.
	tenantNamespaceTimeout time.Duration
	tenantNamespacePoll    time.Duration

	// keptReported is what reportKeptClaims last logged, the kept claims by
	// <namespace>/<statefulset>, so an unchanged set is not logged every pass.
	keptReported map[string]string

	// recordsRefused is whether the last pass found kernel refusing the
	// operator the read of its tenant records, so the refusal is logged
	// when it starts and when it ends, not every pass (noteRecordsRefused).
	recordsRefused bool
}

// New creates a Reconciler. Call Run to start the reconciliation loop.
// configProvider is called on each reconcile to obtain per-service Helm values;
// pass nil if service configs are not available (charts will deploy with empty configs).
// operatorNS is the namespace where the operator pod runs (used for reading
// the gitlab-registry secret when auto_upgrade is enabled).
// checker resolves per-service image tags; the generator uses it as a TagResolver.
// tenantOwned names the services registry.json marks tenant_owned, and
// pinnedTenant the single tenant each pinned one of those is pinned to; the
// caller reads both from the embedded registry, which this package cannot
// reach.
func New(cfg *protoOperator.Config, configProvider ServiceConfigProvider, checker *upgrade.Checker, mgr manager.Manager, log *zap.Logger, operatorNS, series, versionLock string, tenantOwned map[string]bool, pinnedTenant map[string]string) *Reconciler {
	return &Reconciler{
		cfg:            cfg,
		configProvider: configProvider,
		checker:        checker,
		generator:      helm.New(series, versionLock, checker, tenantOwned, pinnedTenant),
		client:         mgr.GetClient(),
		apiReader:      mgr.GetAPIReader(),
		log:            log,
		restCfg:        mgr.GetConfig(),
		mapper:         mgr.GetRESTMapper(),
		operatorNS:     operatorNS,
		series:         series,
		versionLock:    versionLock,
	}
}

// Start implements manager.Runnable so the reconciler can be registered with
// the controller-runtime manager via mgr.Add(). The manager calls Start only
// after the k8s cache is ready, guaranteeing that the initial Resolve() can
// read secrets from the API server.
func (r *Reconciler) Start(ctx context.Context) error {
	return r.Run(ctx)
}

// Run starts the reconciliation loop. It blocks until ctx is cancelled.
// The checker resolves image tags and polls for upgrades.
func (r *Reconciler) Run(ctx context.Context) error {
	r.log.Info("reconciler started", zap.String("namespace", r.namespace()))
	if d := r.cfg.GetDeployment(); d != "" {
		r.log.Info("deployment mode: the operator holds no cluster-wide rights, so it lists no nodes; gateways follow topology.gateway_nodes and node pools are off",
			zap.String("deployment", d),
			zap.Int32("gateway_nodes", r.cfg.GetTopology().GetGatewayNodes()),
		)
	}

	// A fleet deployed by digest (image_digests) is versioned by the pipeline
	// that writes images.yaml, not by registry tags: its images render as
	// <repository>@<digest>, so there is nothing for the poller to resolve,
	// and a resolved operator tag would self-upgrade off the pinned image.
	if len(r.cfg.GetImageDigests()) > 0 {
		r.log.Info("image digests pinned, auto-upgrade disabled",
			zap.Int("digests", len(r.cfg.GetImageDigests())),
		)
	} else {
		// Resolve initial image tags before the first reconcile.
		if _, err := r.checker.Resolve(ctx); err != nil {
			r.log.Warn("failed to resolve initial image tags, will use latest",
				zap.Error(err),
			)
		} else {
			r.log.Info("resolved initial image tags")
		}

		go r.checker.Run(ctx)
	}
	// Without a running checker this never fires.
	upgradeCh := r.checker.Notify()

	ticker := time.NewTicker(ReconcileInterval)
	defer ticker.Stop()

	// Reconcile immediately on startup.
	if err := r.reconcile(ctx); err != nil {
		r.log.Error("initial reconcile failed", zap.Error(err))
	}

	for {
		select {
		case <-ctx.Done():
			r.log.Info("reconciler stopping")
			return nil
		case <-upgradeCh:
			r.log.Info("auto-upgrade: new versions available")
			// Self-upgrade first. If the operator image changed, k8s will restart
			// this pod; the new pod will reconcile services on startup. Only proceed
			// to service reconcile if the operator is already at the new version.
			waiting, err := r.selfUpgrade(ctx)
			if err != nil {
				r.log.Error("operator self-upgrade failed", zap.Error(err))
			}
			if waiting {
				r.log.Info("waiting for the operator target revision")
				continue
			}
		case <-r.TenantChanges:
		case <-ticker.C:
		}
		if err := r.reconcile(ctx); err != nil {
			r.log.Error("reconcile failed", zap.Error(err))
		}
	}
}

// namespace is where the fleet's platform services and its Helm release live:
// tac-<deployment>, or without a deployment operator.yaml's namespace.
func (r *Reconciler) namespace() string {
	return deployment.PlatformNamespace(r.cfg)
}

// selfUpgrade checks whether the operator's own Deployment is running the
// desired version. If not, it patches the container image and returns true
// so the caller can skip the service reconcile — k8s will restart the operator
// pod and the new instance will pick up the service upgrade on startup.
// Returns (false, nil) when the operator is already at the desired version.
func (r *Reconciler) selfUpgrade(ctx context.Context) (bool, error) {
	desiredTag := r.checker.OperatorTag()
	if desiredTag == "" {
		// No resolved version yet; skip self-upgrade.
		return false, nil
	}

	var dep appsv1.Deployment
	reader := r.apiReader
	if reader == nil {
		reader = r.client
	}
	if err := reader.Get(ctx, types.NamespacedName{
		Namespace: r.operatorNS,
		Name:      "schematic-operator",
	}, &dep); err != nil {
		return false, fmt.Errorf("getting operator deployment: %w", err)
	}

	var currentImage string
	for _, container := range dep.Spec.Template.Spec.Containers {
		if container.Name == "schematic-operator" {
			currentImage = container.Image
			break
		}
	}
	// Compare the live image as well as the resolver. Never convert a pinned
	// digest into a tag or update an operator on another release line.
	idx := strings.LastIndex(currentImage, ":")
	prefix := "v" + r.versionLock + "."
	if r.versionLock == "" || idx <= strings.LastIndex(currentImage, "/") || strings.Contains(currentImage, "@") ||
		!strings.HasPrefix(currentImage[idx+1:], prefix) || !strings.HasPrefix(desiredTag, prefix) {
		return false, fmt.Errorf("operator images must be tagged on pinned release line %s", r.versionLock)
	}
	desiredImage := currentImage[:idx+1] + desiredTag
	if currentImage == desiredImage {
		return dep.Spec.Replicas == nil || *dep.Spec.Replicas < 1 || !deploymentReady(&dep, *dep.Spec.Replicas), nil
	}

	r.log.Info("patching operator image",
		zap.String("from", currentImage),
		zap.String("to", desiredImage),
	)

	p := []byte(fmt.Sprintf(
		`{"metadata":{"resourceVersion":%q},"spec":{"template":{"spec":{"containers":[{"name":"schematic-operator","image":%q}]}}}}`,
		dep.ResourceVersion, desiredImage,
	))
	if err := r.client.Patch(ctx, &dep, client.RawPatch(types.StrategicMergePatchType, p)); err != nil {
		return false, fmt.Errorf("patching operator deployment: %w", err)
	}

	return true, nil
}

func (r *Reconciler) reconcile(ctx context.Context) error {
	// A deployment's operator may not list nodes, which are cluster-scoped:
	// a count of 0 leaves topology.gateway_nodes as configured.
	var nodeCount int
	var nodePools bool
	if r.cfg.GetDeployment() == "" {
		var err error
		nodeCount, nodePools, err = r.schedulableNodeCount(ctx)
		if err != nil {
			return fmt.Errorf("counting nodes: %w", err)
		}
	}
	r.log.Info("reconciling", zap.Int("schedulable_nodes", nodeCount), zap.Bool("node_pools", nodePools))

	var sc *ServiceConfigs
	var svcValues map[string]interface{}
	if r.configProvider != nil {
		var err error
		sc, err = r.configProvider(helm.GatewayReplicas(r.cfg, nodeCount))
		if err != nil {
			return fmt.Errorf("building service configs: %w", err)
		}
		if sc != nil {
			svcValues = sc.Values
			if sc.RefusedTenants != nil {
				r.log.Warn("kernel tenant records not deployed", zap.Error(sc.RefusedTenants))
			}
		}
		r.log.Info("built service configs", zap.Int("services", len(svcValues)))
	}

	chartCfg := chartConfig(r.cfg, sc)
	var kernel *protoKernel.Config
	if sc != nil {
		kernel = sc.Kernel
	}
	charts, err := r.generator.WithKernelConfig(kernel).WithServiceSecrets(r.ServiceSecrets).Generate(chartCfg, nodeCount, nodePools)
	if err != nil {
		return fmt.Errorf("generating charts: %w", err)
	}

	deployed, err := r.apply(ctx, charts, sc)
	if err != nil {
		return fmt.Errorf("applying charts: %w", err)
	}
	if deployed == nil {
		return nil
	}

	// The claims of a StatefulSet scaled away are kept, never deleted (#54).
	r.reportKeptClaims(ctx, chartCfg)

	// Prune deployments that are no longer in the chart (e.g. after topology scale-down).
	if err := r.pruneStaleDeployments(ctx, nodeCount); err != nil {
		r.log.Warn("failed to prune stale deployments", zap.Error(err))
	}

	if err := r.replaceStuckOldRevisionPodsIn(ctx, chartCfg); err != nil {
		r.log.Warn("failed to replace pods stuck on an old statefulset revision", zap.Error(err))
	}

	// Do not block bootstrap, tenant discovery or stuck-pod repair on readiness.
	if err := r.checkRevision(ctx, r.namespace(), deployed.Manifest); err != nil {
		return err
	}
	r.log.Info("reconcile complete", zap.Int("revision", deployed.Version), zap.Int("files", len(charts.Files)))
	return nil
}

// chartConfig is cfg with the tenants sc carries from kernel's records
// appended, and their tids added to tenant_ids, so the chart renders their
// tenant-owned instances. cfg itself is not changed.
func chartConfig(cfg *protoOperator.Config, sc *ServiceConfigs) *protoOperator.Config {
	if sc == nil || (len(sc.Tenants) == 0 && len(sc.TenantIds) == 0) {
		return cfg
	}
	withTenants := proto.Clone(cfg).(*protoOperator.Config)
	withTenants.Tenants = append(withTenants.Tenants, sc.Tenants...)
	if len(sc.TenantIds) > 0 {
		tids := make(map[string]string, len(withTenants.TenantIds)+len(sc.TenantIds))
		for tenant, tid := range withTenants.TenantIds {
			tids[tenant] = tid
		}
		for tenant, tid := range sc.TenantIds {
			tids[tenant] = tid
		}
		withTenants.TenantIds = tids
	}
	return withTenants
}

// schedulableNodeCount returns the number of Ready, non-tainted worker nodes,
// and whether the cluster has a core pool (helm.NodePoolLabel).
func (r *Reconciler) schedulableNodeCount(ctx context.Context) (int, bool, error) {
	var nodeList corev1.NodeList
	if err := r.client.List(ctx, &nodeList, &client.ListOptions{
		LabelSelector: labels.Everything(),
	}); err != nil {
		return 0, false, err
	}
	count, nodePools := countSchedulableNodes(nodeList.Items)
	return count, nodePools, nil
}

// countSchedulableNodes counts the Ready, schedulable nodes. Once any of them is
// labelled as the core pool, only core nodes count: the count sizes the
// one-per-node gateways, and gateways run on the core pool, so a tenant node
// added for tenant load must not add a gateway that cannot schedule.
func countSchedulableNodes(nodes []corev1.Node) (int, bool) {
	all, core := 0, 0
	for _, node := range nodes {
		if node.Spec.Unschedulable {
			continue
		}
		for _, cond := range node.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				all++
				if node.Labels[helm.NodePoolLabel] == helm.CorePool {
					core++
				}
				break
			}
		}
	}
	if core > 0 {
		return core, true
	}
	return all, false
}

// RecordsGates says what one pass's read of kernel's tenant records allows.
// prune: tenant namespaces no tenant names any more may be deleted. Without a
// provider operator.yaml lists every tenant there is; with one, only a read of
// kernel's records may delete a namespace (TenantsComplete), never a refusal.
// tenantsRead: a running release may be upgraded. Until kernel's records are
// read the chart lists operator.yaml's tenants alone, and a running release is
// left as it is rather than lose the record tenants' instances (applyRelease);
// a legacy refusal also requires coverage from syncTenantNamespaces.
func RecordsGates(hasProvider bool, sc *ServiceConfigs) (prune, tenantsRead bool) {
	prune = !hasProvider || (sc != nil && sc.TenantsComplete && !sc.ActiveOnly)
	tenantsRead = !hasProvider || sc == nil || sc.TenantsComplete || sc.RecordsRefused != nil
	return prune, tenantsRead
}

// SyncTenantNamespaces is a pass's tenant namespace step: it brings the
// TenantNamespace objects to the tenants of the pass's chart config
// (chartConfig of sc; syncTenantNamespaces), deleting one that no tenant
// names any more only when sc's read of kernel's records allows it
// (RecordsGates), and says whether the running release may then be upgraded
// (tenantsRead).
func (r *Reconciler) SyncTenantNamespaces(ctx context.Context, sc *ServiceConfigs) (tenantsRead bool, err error) {
	prune, tenantsRead := RecordsGates(r.configProvider != nil, sc)
	r.noteRecordsRefused(sc)
	covered, err := r.syncTenantNamespaces(ctx, chartConfig(r.cfg, sc), prune)
	if err != nil {
		return false, fmt.Errorf("syncing tenant namespaces: %w", err)
	}
	return tenantsRead && covered, nil
}

// noteRecordsRefused logs when kernel starts or stops refusing the operator
// the read of its tenant records: once per change, not every pass.
func (r *Reconciler) noteRecordsRefused(sc *ServiceConfigs) {
	var refused error
	if sc != nil {
		refused = sc.RecordsRefused
	}
	switch {
	case refused != nil && !r.recordsRefused:
		r.log.Warn("kernel refuses this operator's read of its tenant records; checking bootstrap tenant coverage",
			zap.Error(refused))
	case refused == nil && r.recordsRefused:
		r.log.Info("kernel no longer refuses this operator's read of its tenant records")
	}
	r.recordsRefused = refused != nil
}

// apply installs or upgrades the "schematic" Helm release using the in-memory
// chart files produced by the generator. A nil release means tenant discovery
// is incomplete. A fresh cluster can still install to start kernel.
func (r *Reconciler) apply(ctx context.Context, charts *helm.Charts, sc *ServiceConfigs) (*helmrelease.Release, error) {
	ns := r.namespace()

	getter := &inClusterGetter{
		restCfg:   r.restCfg,
		mapper:    r.mapper,
		namespace: ns,
	}

	actionCfg := new(action.Configuration)
	if err := actionCfg.Init(getter, ns, "secret", func(format string, v ...interface{}) {
		r.log.Sugar().Debugf(format, v...)
	}); err != nil {
		return nil, fmt.Errorf("initialising helm action config: %w", err)
	}
	actionCfg.Releases.MaxHistory = 10
	return r.ApplyCharts(ctx, actionCfg, charts, sc)
}

// ApplyCharts is apply on an initialised Helm configuration.
func (r *Reconciler) ApplyCharts(ctx context.Context, actionCfg *action.Configuration, charts *helm.Charts, sc *ServiceConfigs) (*helmrelease.Release, error) {
	ns := r.namespace()
	buffered := make([]*helmloader.BufferedFile, 0, len(charts.Files))
	for name, data := range charts.Files {
		buffered = append(buffered, &helmloader.BufferedFile{
			Name: name,
			Data: data,
		})
	}

	ch, err := helmloader.LoadFiles(buffered)
	if err != nil {
		return nil, fmt.Errorf("loading helm chart from memory: %w", err)
	}

	svcValues := map[string]interface{}{}
	if sc != nil && sc.Values != nil {
		svcValues = sc.Values
	}
	// Reject another line before even creating or pruning tenant namespaces.
	// Recheck in applyRelease because namespace readiness can take minutes.
	if _, _, err := latestRelease(actionCfg, ch, ns, svcValues); err != nil && err != helmdriver.ErrReleaseNotFound {
		return nil, err
	}
	tenantsRead, err := r.SyncTenantNamespaces(ctx, sc)
	if err != nil {
		return nil, err
	}
	// Kernel refusing the read may still upgrade an ordinary release. Taking
	// over the installer's needs the records themselves. sc is set here: its
	// values gave the installation binding that a takeover requires.
	_, takeover, err := latestRelease(actionCfg, ch, ns, svcValues)
	if err != nil && err != helmdriver.ErrReleaseNotFound {
		return nil, err
	}
	if takeover && !sc.TenantsComplete {
		tenantsRead = false
	}
	if err := r.applyRelease(ctx, actionCfg, ch, ns, svcValues, tenantsRead); err != nil || !tenantsRead {
		return nil, err
	}
	latest, err := LatestOrdinaryRelease(actionCfg, ch)
	if err != nil {
		return nil, err
	}
	desired, err := renderManifest(ch, ns, svcValues)
	if err != nil {
		return nil, err
	}
	if latest.Info.Status != helmrelease.StatusDeployed || latest.Manifest != desired {
		return nil, fmt.Errorf("release revision %d has not deployed the target manifest", latest.Version)
	}
	return latest, nil
}

// An owner-managed chart must use the separate installer and guarded repair.
// Even on the same line, ordinary Helm upgrades can prune tenant workloads.
func ordinaryFleetChart(ch *helmchart.Chart) bool {
	if ch == nil || ch.Metadata == nil {
		return false
	}
	_, owned := ch.Metadata.Annotations["tacplus.dev/ownership"]
	return !owned
}

// latestRelease is LatestOrdinaryRelease, except that it also returns the
// latest revision while the ordinary chart ch may take over the fresh
// installer's release. A legacy fleet-v1 without Kernel provisioning must
// match the namespace, release line and installation binding in vals.
// An ordinary attempt that failed or was cut short over that
// release, with the same namespace, line and binding, is still a takeover.
// There is no way back.
func latestRelease(cfg *action.Configuration, ch *helmchart.Chart, ns string, vals map[string]interface{}) (latest *helmrelease.Release, takeover bool, err error) {
	latest, err = LatestOrdinaryRelease(cfg, ch)
	if err == nil || err == helmdriver.ErrReleaseNotFound || !ordinaryFleetChart(ch) {
		return latest, false, err
	}
	history, histErr := cfg.Releases.History(releaseName)
	if histErr != nil {
		return nil, false, histErr
	}
	releaseutil.Reverse(history, releaseutil.SortByRevision)
	next := releaseKernelConfig(vals)
	if next.GetInstallation() == nil || next.GetTenantNamespaceDeployment() != "" {
		return nil, false, err
	}
	// Whether an ordinary revision may have completed, which ends the takeover.
	// A cut short replay reads the same, but none has while the installer's
	// revision is still deployed.
	completed := false
	for i, rel := range history {
		meta := rel.Chart.Metadata
		k := releaseKernelConfig(rel.Config)
		if rel.Namespace != ns || meta.AppVersion == "" || meta.AppVersion != ch.Metadata.AppVersion ||
			k.GetTenantNamespaceDeployment() != "" || !proto.Equal(k.GetInstallation(), next.GetInstallation()) {
			break
		}
		if meta.Annotations["tacplus.dev/ownership"] == "fleet-v1" {
			// Helm supersedes it shortly before the attempt is complete.
			if rel.Info.Status == helmrelease.StatusDeployed || i > 0 && !completed && revisionCompleted(rel) {
				return history[0], true, nil
			}
			break
		}
		// Only unfinished ordinary attempts may lie over the installer's.
		if !ordinaryFleetChart(rel.Chart) || rel.Info.Status == helmrelease.StatusDeployed {
			break
		}
		completed = completed || revisionCompleted(rel)
	}
	return latest, false, err
}

// kernelInstallation is the installation the kernel deployed with vals is
// bound to, or nil. Only a fleet of one kernel has one.
func kernelInstallation(vals map[string]interface{}) *protoKernel.KernelInstallation {
	return releaseKernelConfig(vals).GetInstallation()
}

func releaseKernelConfig(vals map[string]interface{}) *protoKernel.Config {
	kernel, _ := vals["kernel0"].(map[string]interface{})
	config, _ := kernel["config"].(string)
	k, err := protoKernel.ConfigFromBytes([]byte(config))
	if err != nil {
		return nil
	}
	return k
}

// LatestOrdinaryRelease checks chart ownership and the MAJOR-MINOR series.
// Check before handling pending operations, even when the manifests match.
func LatestOrdinaryRelease(cfg *action.Configuration, ch *helmchart.Chart) (*helmrelease.Release, error) {
	if !ordinaryFleetChart(ch) {
		return nil, errors.New("ordinary reconciliation requires a legacy chart")
	}
	latest, err := cfg.Releases.Last(releaseName)
	if err != nil {
		return nil, err
	}
	check := func(rev *helmrelease.Release) error {
		if rev == nil || rev.Info == nil || !ordinaryFleetChart(rev.Chart) {
			return errors.New("ordinary reconciliation cannot change an owner-managed release")
		}
		if rev.Chart.Metadata.AppVersion == "" || rev.Chart.Metadata.AppVersion != ch.Metadata.AppVersion {
			return fmt.Errorf("rolling release line change to %q is disabled", ch.Metadata.AppVersion)
		}
		return nil
	}
	if err := check(latest); err != nil {
		return nil, err
	}
	// Helm can diff against an older deployed revision after a failed
	// upgrade. The latest attempt alone does not identify the live chart.
	if latest.Info.Status != helmrelease.StatusDeployed {
		deployed, err := cfg.Releases.Deployed(releaseName)
		if err == nil {
			if err := check(deployed); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, helmdriver.ErrNoDeployedReleases) {
			return nil, fmt.Errorf("checking deployed helm revision: %w", err)
		} else {
			// Helm can supersede the fleet before completing the takeover.
			// Only latestRelease may allow a matching legacy takeover.
			history, err := cfg.Releases.History(releaseName)
			if err != nil {
				return nil, err
			}
			releaseutil.Reverse(history, releaseutil.SortByRevision)
			for _, rel := range history {
				if !ordinaryFleetChart(rel.Chart) {
					return nil, check(rel)
				}
				// A failed replay can supersede a pending rollback. Helm sets
				// "Rollback to ..." before applying it, so it proves no handover.
				if revisionCompleted(rel) && !strings.HasPrefix(rel.Info.Description, "Rollback to ") {
					break
				}
			}
		}
	}
	return latest, nil
}

// applyRelease installs the release when there is none, otherwise brings the
// existing one to ch rendered with svcValues.
//
// tenantsRead false says ch was rendered before kernel's tenant records were
// read, so it lacks every record tenant's instances: a running release is then
// left unchanged, since upgrading it would delete them until the read. A
// release that does not exist yet is installed all the same: on a fresh
// cluster kernel, and so its records, exists only once it is.
func (r *Reconciler) applyRelease(ctx context.Context, actionCfg *action.Configuration, ch *helmchart.Chart, ns string, svcValues map[string]interface{}, tenantsRead bool) error {
	latest, takeover, histErr := latestRelease(actionCfg, ch, ns, svcValues)

	switch {
	case histErr == helmdriver.ErrReleaseNotFound:
		if err := SyncServiceSecrets(ctx, r.apiReader, r.client, ns, r.ServiceSecrets, r.cfg.GetDeployment() == ""); err != nil {
			return err
		}
		return r.helmInstall(actionCfg, ch, ns, svcValues)
	case histErr != nil:
		return fmt.Errorf("querying helm release history: %w", histErr)
	default:
		if !takeover {
			if recovered, err := recoverStalePendingRelease(actionCfg, latest, r.log); err != nil {
				return err
			} else if recovered {
				return nil
			}
		}
		if !tenantsRead {
			r.log.Info("helm release left unchanged until kernel's tenant records are read",
				zap.String("release", latest.Name),
				zap.Int("version", latest.Version),
			)
			return nil
		}
		if takeover && latest.Info.Status.IsPending() {
			return r.finishTakeover(actionCfg, latest)
		}
		if err := r.removeKernelHotfixDrift(ctx, ns); err != nil {
			return fmt.Errorf("removing kernel hotfix drift: %w", err)
		}
		// Helm writes a new revision on every upgrade, changed or not, and
		// this runs every ReconcileInterval: upgrading only when the render
		// differs from the deployed revision keeps history from churning.
		desired, err := renderManifest(ch, ns, svcValues)
		if err != nil {
			return fmt.Errorf("rendering chart: %w", err)
		}
		if err := SyncServiceSecrets(ctx, r.apiReader, r.client, ns, r.ServiceSecrets, false); err != nil {
			return err
		}
		// A takeover changes the chart's owner even when no object changes.
		if !takeover && latest.Info.Status == helmrelease.StatusDeployed && latest.Manifest == desired {
			r.log.Debug("helm release unchanged, skipping upgrade",
				zap.String("release", latest.Name),
				zap.Int("version", latest.Version),
			)
			return nil
		}
		if err := r.reconcileImmutableStatefulSetFields(ctx, ns, ch, svcValues); err != nil {
			return fmt.Errorf("reconciling immutable statefulset fields: %w", err)
		}
		return r.helmUpgrade(actionCfg, ch, svcValues)
	}
}

// finishTakeover applies the revision of a takeover that was cut short again.
// Rolling back to the installer's release would delete the tenants' workloads
// and Stratum claims it created.
func (r *Reconciler) finishTakeover(cfg *action.Configuration, latest *helmrelease.Release) error {
	if stale, age := isStalePendingRelease(latest, time.Now()); !stale {
		return fmt.Errorf("helm release %s revision %d is %s for %s; waiting before recovery",
			latest.Name, latest.Version, latest.Info.Status, age.Truncate(time.Second))
	}
	r.log.Warn("finishing an interrupted takeover", zap.String("release", latest.Name), zap.Int("version", latest.Version))
	replay := action.NewRollback(cfg)
	replay.Version = latest.Version
	replay.MaxHistory = 10
	if err := replay.Run(latest.Name); err != nil {
		return fmt.Errorf("finishing the takeover of revision %d: %w", latest.Version, err)
	}
	return nil
}

// RecoverStalePendingRelease recovers the named release when its latest
// revision is stale and pending, the same way the reconciler recovers its own
// fleet release. It exists for the release the reconciler does not upgrade:
// the operator's own, which deploy-operator.sh upgrades with the helm CLI. A
// helm process that dies without a catchable signal (SIGKILL, SIGHUP, a lost
// API connection) leaves that release pending-upgrade, and every later upgrade
// refuses with "another operation is in progress". A release that does not
// exist or is not pending is left alone and reports false.
func RecoverStalePendingRelease(cfg *action.Configuration, name string, log *zap.Logger) (bool, error) {
	latest, err := cfg.Releases.Last(name)
	if errors.Is(err, helmdriver.ErrReleaseNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("querying helm release history: %w", err)
	}
	return recoverStalePendingRelease(cfg, latest, log)
}

func recoverStalePendingRelease(cfg *action.Configuration, latest *helmrelease.Release, log *zap.Logger) (bool, error) {
	if latest == nil || latest.Info == nil || !latest.Info.Status.IsPending() {
		return false, nil
	}

	if latest.Name == releaseName && !ordinaryFleetChart(latest.Chart) {
		return false, errors.New("owner-managed release requires installer recovery")
	}
	stale, age := isStalePendingRelease(latest, time.Now())
	if !stale {
		return false, fmt.Errorf("helm release %s revision %d is %s for %s; waiting before recovery",
			latest.Name,
			latest.Version,
			latest.Info.Status,
			age.Truncate(time.Second),
		)
	}

	deployed, err := rollbackTargetRevision(cfg, latest)
	if errors.Is(err, errNoRollbackTarget) {
		return uninstallStalePendingRelease(latest, cfg, age, log)
	}
	if err != nil {
		return false, fmt.Errorf("helm release %s revision %d is stale %s but no rollback revision is available: %w",
			latest.Name,
			latest.Version,
			latest.Info.Status,
			err,
		)
	}

	if latest.Name == releaseName && !ordinaryFleetChart(deployed.Chart) {
		return false, errors.New("cannot roll back to an owner-managed release")
	}
	if latest.Name == releaseName && (deployed.Chart.Metadata.AppVersion != latest.Chart.Metadata.AppVersion) {
		return false, fmt.Errorf("refusing rollback across fleet release lines")
	}
	log.Warn("recovering stale pending Helm release",
		zap.String("release", latest.Name),
		zap.Int("pending_revision", latest.Version),
		zap.String("pending_status", latest.Info.Status.String()),
		zap.Duration("age", age.Truncate(time.Second)),
		zap.Int("rollback_revision", deployed.Version),
	)

	rollback := action.NewRollback(cfg)
	rollback.Version = deployed.Version
	rollback.MaxHistory = 10
	rollback.Timeout = 5 * time.Minute
	rollback.CleanupOnFail = true
	if err := rollback.Run(latest.Name); err != nil {
		return false, fmt.Errorf("recovering stale pending Helm release by rolling back to revision %d: %w", deployed.Version, err)
	}

	log.Info("stale pending Helm release recovered; desired chart will apply on next reconcile",
		zap.String("release", latest.Name),
		zap.Int("recovered_revision", latest.Version),
		zap.Int("rollback_revision", deployed.Version),
	)
	return true, nil
}

// uninstallStalePendingRelease recovers a stale pending release that has no prior
// revision to roll back to — an interrupted first install. There is no earlier state to
// return to, so the stuck release is removed and the next reconcile installs cleanly.
func uninstallStalePendingRelease(latest *helmrelease.Release, cfg *action.Configuration, age time.Duration, log *zap.Logger) (bool, error) {
	log.Warn("uninstalling stale pending Helm release with no prior revision",
		zap.String("release", latest.Name),
		zap.Int("pending_revision", latest.Version),
		zap.String("pending_status", latest.Info.Status.String()),
		zap.Duration("age", age.Truncate(time.Second)),
	)

	uninstall := action.NewUninstall(cfg)
	uninstall.Timeout = 5 * time.Minute
	if _, err := uninstall.Run(latest.Name); err != nil {
		return false, fmt.Errorf("recovering stale pending Helm release by uninstalling revision %d: %w", latest.Version, err)
	}

	log.Info("stale pending Helm release uninstalled; a clean install will run on next reconcile",
		zap.String("release", latest.Name),
		zap.Int("uninstalled_revision", latest.Version),
	)
	return true, nil
}

// errNoRollbackTarget reports that the release has no prior revision to return to, as
// opposed to the history query itself failing. A stale pending release in that state is
// an interrupted first install, which is recovered by uninstalling rather than rolling back.
var errNoRollbackTarget = errors.New("release has no prior revision to roll back to")

// rollbackTargetRevision picks the revision a stale pending release should be rolled
// back to: the revision immediately before the stuck one, and only if that revision
// completed. It must not be found by status alone. Helm marks the previous revision
// superseded as soon as an upgrade starts, a failed upgrade can leave its own revision
// superseded, and an upgrade only supersedes the one revision it replaced, so an older
// revision can keep status deployed indefinitely — on dev that made recovery roll the
// operator back a week, to revision 48, instead of to 55. Rather than reach past the
// immediate predecessor, recovery refuses and leaves the release for a human. With no
// prior revision at all it returns errNoRollbackTarget.
func rollbackTargetRevision(cfg *action.Configuration, latest *helmrelease.Release) (*helmrelease.Release, error) {
	history, err := cfg.Releases.History(latest.Name)
	if err != nil {
		return nil, fmt.Errorf("querying release history: %w", err)
	}

	var previous *helmrelease.Release
	for _, rel := range history {
		if rel.Info == nil || rel.Version >= latest.Version {
			continue
		}
		if previous == nil || rel.Version > previous.Version {
			previous = rel
		}
	}
	if previous == nil {
		return nil, errNoRollbackTarget
	}
	if previous.Version != latest.Version-1 {
		return nil, fmt.Errorf("revision %d, immediately before the pending one, is missing from history (newest older revision is %d)",
			latest.Version-1, previous.Version)
	}
	if !revisionCompleted(previous) {
		return nil, fmt.Errorf("revision %d, immediately before the pending one, did not complete (%s: %q); refusing to roll back further",
			previous.Version, previous.Info.Status, previous.Info.Description)
	}
	return previous, nil
}

// revisionCompleted reports whether a revision was ever applied successfully: it is the
// deployed one, or it was superseded after Helm recorded it complete. A superseded
// revision whose description records a failure never completed.
func revisionCompleted(rel *helmrelease.Release) bool {
	switch rel.Info.Status {
	case helmrelease.StatusDeployed:
		return true
	case helmrelease.StatusSuperseded:
		d := rel.Info.Description
		return d == "Install complete" || d == "Upgrade complete" || strings.HasPrefix(d, "Rollback to ")
	default:
		return false
	}
}

func isStalePendingRelease(rel *helmrelease.Release, now time.Time) (bool, time.Duration) {
	if rel == nil || rel.Info == nil || !rel.Info.Status.IsPending() {
		return false, 0
	}
	if rel.Info.LastDeployed.IsZero() {
		return false, 0
	}
	age := now.Sub(rel.Info.LastDeployed.Time)
	return age >= StalePendingReleaseAge, age
}

func (r *Reconciler) helmInstall(cfg *action.Configuration, ch *helmchart.Chart, ns string, vals map[string]interface{}) error {
	install := action.NewInstall(cfg)
	install.ReleaseName = releaseName
	install.Namespace = ns
	// A deployment's namespace is the top pipeline's to create, and its
	// operator may not create namespaces.
	install.CreateNamespace = r.cfg.GetDeployment() == ""
	install.Wait = false

	rel, err := install.Run(ch, vals)
	if err != nil {
		return fmt.Errorf("helm install: %w", err)
	}
	r.log.Info("helm install succeeded",
		zap.String("release", rel.Name),
		zap.Int("version", rel.Version),
	)
	return nil
}

func (r *Reconciler) helmUpgrade(cfg *action.Configuration, ch *helmchart.Chart, vals map[string]interface{}) error {
	upgrade := action.NewUpgrade(cfg)
	upgrade.Wait = false
	upgrade.MaxHistory = 10

	rel, err := upgrade.Run(releaseName, ch, vals)
	if err != nil {
		return fmt.Errorf("helm upgrade: %w", err)
	}
	r.log.Info("helm upgrade succeeded",
		zap.String("release", rel.Name),
		zap.Int("version", rel.Version),
	)
	return nil
}

func (r *Reconciler) removeKernelHotfixDrift(ctx context.Context, ns string) error {
	var st appsv1.StatefulSet
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: "kernel"}, &st); err != nil {
		return client.IgnoreNotFound(err)
	}

	if st.Labels[helm.ManagedByLabel] != helm.ManagedByValue {
		return nil
	}

	changed := false
	for i := range st.Spec.Template.Spec.Containers {
		container := &st.Spec.Template.Spec.Containers[i]
		if container.Name != "kernel" {
			continue
		}
		if containsKernelHotfix(container.Command) || containsKernelHotfix(container.Args) {
			container.Command = nil
			container.Args = nil
			changed = true
		}
		mounts, removed := filterHotfixVolumeMounts(container.VolumeMounts)
		if removed {
			container.VolumeMounts = mounts
			changed = true
		}
	}

	volumes, removed := filterHotfixVolumes(st.Spec.Template.Spec.Volumes)
	if removed {
		st.Spec.Template.Spec.Volumes = volumes
		changed = true
	}

	if !changed {
		return nil
	}

	if r.log != nil {
		r.log.Warn("removing kernel hotfix drift from StatefulSet before helm upgrade",
			zap.String("namespace", ns),
		)
	}
	return r.client.Update(ctx, &st)
}

// reconcileImmutableStatefulSetFields brings live StatefulSets into a shape the
// coming Helm upgrade can patch.
//
// Kubernetes forbids patching everything in a StatefulSet's spec except
// replicas, ordinals, template, updateStrategy, persistentVolumeClaimRetentionPolicy
// and minReadySeconds. A chart change to any other field — most commonly a
// volumeClaimTemplates storage bump — makes the whole `helm upgrade` fail at that
// resource, which leaves every service after it in the single combined release
// un-rolled. So the forbidden change is serviced here, before Helm sees it:
//
//   - A grown volumeClaimTemplates storage request and nothing else: the live
//     PVCs are expanded in place first (when their StorageClass allows it), then
//     the StatefulSet is deleted with an orphan propagation policy like any
//     other forbidden-field case below — its own template still names the old
//     size, so left alone the very next Helm upgrade hits the identical
//     rejection Kubernetes gave this one. Expanding first means the PVCs the
//     recreated StatefulSet re-adopts are already the right size.
//   - Anything else: the StatefulSet is deleted with an orphan propagation
//     policy so its pods keep running, and the Helm upgrade recreates it and
//     re-adopts them.
//
// Except a claim template the live StatefulSet lacks: a running pod cannot
// gain a volume, so the recreated set could neither update nor replace the pods
// it re-adopts, and nothing moves their data onto the new claims. A tenant's
// in-memory Stratum gaining its members' journals (stratum#87) is that change.
// Then nothing is deleted and the upgrade is refused, naming the StatefulSet
// to delete with its pods by hand.
func (r *Reconciler) reconcileImmutableStatefulSetFields(ctx context.Context, ns string, ch *helmchart.Chart, vals map[string]interface{}) error {
	desired, err := renderStatefulSetsByNamespace(ch, ns, vals)
	if err != nil {
		return fmt.Errorf("rendering chart statefulsets: %w", err)
	}
	if len(desired) == 0 {
		return nil
	}

	// Each StatefulSet is read where the chart renders it: the platform
	// namespace, or a tenant's for a tenant's instance (stratum-<tenant>, #82),
	// and no other namespace. The manager's cache holds the operator's
	// namespaces only, not a tenant's: a tenant namespace is read from the API
	// server, as reportKeptClaims does.
	tenantReader := r.apiReader
	if tenantReader == nil {
		tenantReader = r.client
	}
	type liveSet struct {
		st     *appsv1.StatefulSet
		reader client.Reader
	}
	var lives []liveSet
	for _, stNs := range sortedKeys(desired) {
		var reader client.Reader = r.client
		if stNs != ns {
			reader = tenantReader
		}
		var liveList appsv1.StatefulSetList
		if err := reader.List(ctx, &liveList, &client.ListOptions{Namespace: stNs}); err != nil {
			return fmt.Errorf("listing statefulsets in %s: %w", stNs, err)
		}
		for i := range liveList.Items {
			lives = append(lives, liveSet{&liveList.Items[i], reader})
		}
	}

	// Helm annotates every object of the release with the release's
	// namespace, the platform's, wherever the object runs.
	ours := func(live *appsv1.StatefulSet) *appsv1.StatefulSet {
		want := desired[live.Namespace][live.Name]
		if want == nil || live.Annotations[helmReleaseNameAnnotation] != releaseName || live.Annotations[helmReleaseNamespaceAnnotation] != ns {
			return nil
		}
		return want
	}
	var refused []string
	for _, l := range lives {
		if want := ours(l.st); want != nil {
			if gained := gainedClaimTemplates(l.st, want); len(gained) > 0 {
				refused = append(refused, fmt.Sprintf("%s/%s gains claim templates %v (kubectl delete statefulset -n %s %s)",
					l.st.Namespace, l.st.Name, gained, l.st.Namespace, l.st.Name))
			}
		}
	}
	if len(refused) > 0 {
		return fmt.Errorf("not recreating StatefulSets whose running pods cannot gain the claims the chart adds, and whose data nothing moves onto them: %s; deleting each with its pods discards what it holds, then reconcile again",
			strings.Join(refused, "; "))
	}

	for _, l := range lives {
		live := l.st
		want := ours(live)
		if want == nil {
			continue
		}

		forbidden, grown := immutableStatefulSetDiff(live, want)
		if len(forbidden) == 0 && len(grown) == 0 {
			continue
		}

		if len(grown) > 0 {
			r.expandStatefulSetPVCs(ctx, l.reader, live, grown)
		}

		fields := forbidden
		if len(grown) > 0 {
			for name := range grown {
				fields = append(fields, "volumeClaimTemplates["+name+"].storage (grown)")
			}
		}
		r.log.Warn("recreating StatefulSet: the chart changes fields Kubernetes forbids patching; deleting with orphaned pods so the helm upgrade recreates it",
			zap.String("namespace", live.Namespace),
			zap.String("name", live.Name),
			zap.Strings("fields", fields),
		)
		if err := r.client.Delete(ctx, live, client.PropagationPolicy(metav1.DeletePropagationOrphan)); err != nil {
			return fmt.Errorf("orphan-deleting statefulset %s/%s: %w", live.Namespace, live.Name, err)
		}
	}
	return nil
}

// renderManifest renders the chart client-side, exactly as the coming upgrade
// will render it, and returns the manifest Helm would store for the revision.
// The generated templates read neither .Capabilities nor live cluster state,
// so a client-only render matches the server-side one.
func renderManifest(ch *helmchart.Chart, ns string, vals map[string]interface{}) (string, error) {
	install := action.NewInstall(new(action.Configuration))
	install.ReleaseName = releaseName
	install.Namespace = ns
	install.DryRun = true
	install.ClientOnly = true

	rel, err := install.Run(ch, vals)
	if err != nil {
		return "", fmt.Errorf("helm dry-run render: %w", err)
	}
	return rel.Manifest, nil
}

// renderStatefulSets renders the chart as renderManifest does and returns the
// StatefulSets it declares by name.
func renderStatefulSets(ch *helmchart.Chart, ns string, vals map[string]interface{}) (map[string]*appsv1.StatefulSet, error) {
	byNs, err := renderStatefulSetsByNamespace(ch, ns, vals)
	if err != nil {
		return nil, err
	}
	out := map[string]*appsv1.StatefulSet{}
	for _, sets := range byNs {
		maps.Copy(out, sets)
	}
	return out, nil
}

// renderStatefulSetsByNamespace renders the chart as renderManifest does and
// returns the StatefulSets it declares by namespace, then name. One that names
// no namespace is in the release's, ns, as Helm installs it.
func renderStatefulSetsByNamespace(ch *helmchart.Chart, ns string, vals map[string]interface{}) (map[string]map[string]*appsv1.StatefulSet, error) {
	manifest, err := renderManifest(ch, ns, vals)
	if err != nil {
		return nil, err
	}

	out := map[string]map[string]*appsv1.StatefulSet{}
	for _, doc := range releaseutil.SplitManifests(manifest) {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := k8syaml.Unmarshal([]byte(doc), &head); err != nil || head.Kind != "StatefulSet" {
			continue
		}
		var st appsv1.StatefulSet
		if err := k8syaml.Unmarshal([]byte(doc), &st); err != nil {
			return nil, fmt.Errorf("decoding rendered statefulset: %w", err)
		}
		if st.Namespace == "" {
			st.Namespace = ns
		}
		if out[st.Namespace] == nil {
			out[st.Namespace] = map[string]*appsv1.StatefulSet{}
		}
		out[st.Namespace][st.Name] = &st
	}
	return out, nil
}

// immutableStatefulSetDiff compares the StatefulSet spec fields Kubernetes
// refuses to patch on a live object. It returns the ones that genuinely differ,
// and separately, keyed by volumeClaimTemplate name, the storage requests that
// only grew — the one forbidden change that can be serviced by expanding the
// live PVCs instead of recreating the StatefulSet.
//
// Only fields the chart actually sets are compared. A live StatefulSet carries
// server-side defaults (volumeMode, storageClassName, the whole status subtree)
// that the rendered manifest omits, and comparing those would report drift on
// every reconcile and orphan-delete the fleet in a loop.
func immutableStatefulSetDiff(live, desired *appsv1.StatefulSet) ([]string, map[string]resource.Quantity) {
	var forbidden []string
	grown := map[string]resource.Quantity{}

	if desired.Spec.ServiceName != "" && desired.Spec.ServiceName != live.Spec.ServiceName {
		forbidden = append(forbidden, "spec.serviceName")
	}
	if desired.Spec.PodManagementPolicy != "" && desired.Spec.PodManagementPolicy != live.Spec.PodManagementPolicy {
		forbidden = append(forbidden, "spec.podManagementPolicy")
	}
	if desired.Spec.Selector != nil && !apiequality.Semantic.DeepEqual(desired.Spec.Selector, live.Spec.Selector) {
		forbidden = append(forbidden, "spec.selector")
	}

	if len(desired.Spec.VolumeClaimTemplates) != len(live.Spec.VolumeClaimTemplates) {
		return append(forbidden, "spec.volumeClaimTemplates"), nil
	}

	liveTemplates := make(map[string]*corev1.PersistentVolumeClaim, len(live.Spec.VolumeClaimTemplates))
	for i := range live.Spec.VolumeClaimTemplates {
		liveTemplates[live.Spec.VolumeClaimTemplates[i].Name] = &live.Spec.VolumeClaimTemplates[i]
	}

	for i := range desired.Spec.VolumeClaimTemplates {
		want := &desired.Spec.VolumeClaimTemplates[i]
		have, ok := liveTemplates[want.Name]
		if !ok {
			forbidden = append(forbidden, "spec.volumeClaimTemplates["+want.Name+"]")
			continue
		}
		if !apiequality.Semantic.DeepEqual(want.Spec.AccessModes, have.Spec.AccessModes) ||
			(want.Spec.StorageClassName != nil && !apiequality.Semantic.DeepEqual(want.Spec.StorageClassName, have.Spec.StorageClassName)) ||
			(want.Spec.VolumeMode != nil && !apiequality.Semantic.DeepEqual(want.Spec.VolumeMode, have.Spec.VolumeMode)) ||
			(want.Spec.Selector != nil && !apiequality.Semantic.DeepEqual(want.Spec.Selector, have.Spec.Selector)) {
			forbidden = append(forbidden, "spec.volumeClaimTemplates["+want.Name+"].spec")
			continue
		}

		wantSize := want.Spec.Resources.Requests[corev1.ResourceStorage]
		haveSize := have.Spec.Resources.Requests[corev1.ResourceStorage]
		switch wantSize.Cmp(haveSize) {
		case 1:
			grown[want.Name] = wantSize
		case -1:
			// A PVC cannot shrink, so there is nothing to patch: recreate the
			// StatefulSet so at least its template matches the chart again.
			forbidden = append(forbidden, "spec.volumeClaimTemplates["+want.Name+"].spec.resources.requests.storage")
		}
	}

	if len(forbidden) > 0 {
		return forbidden, nil
	}
	return nil, grown
}

// gainedClaimTemplates names desired's volumeClaimTemplates that live lacks.
func gainedClaimTemplates(live, desired *appsv1.StatefulSet) []string {
	have := map[string]bool{}
	for _, t := range live.Spec.VolumeClaimTemplates {
		have[t.Name] = true
	}
	var gained []string
	for _, t := range desired.Spec.VolumeClaimTemplates {
		if !have[t.Name] {
			gained = append(gained, t.Name)
		}
	}
	return gained
}

// expandStatefulSetPVCs grows the live PVCs of a StatefulSet whose chart
// volumeClaimTemplates asked for more storage. A StatefulSet's PVCs carry the
// labels of its selector and are named <template>-<statefulset>-<ordinal>.
//
// The PVCs are listed with reader, the one that can read st's namespace.
//
// Nothing here fails the reconcile: a PVC that cannot be grown is a problem for
// that one volume, not a reason to leave the rest of the fleet un-rolled.
func (r *Reconciler) expandStatefulSetPVCs(ctx context.Context, reader client.Reader, st *appsv1.StatefulSet, grown map[string]resource.Quantity) {
	selector, err := metav1.LabelSelectorAsSelector(st.Spec.Selector)
	if err != nil {
		r.log.Warn("cannot expand StatefulSet PVCs: unusable selector",
			zap.String("name", st.Name),
			zap.Error(err),
		)
		return
	}

	var pvcs corev1.PersistentVolumeClaimList
	if err := reader.List(ctx, &pvcs, &client.ListOptions{
		Namespace:     st.Namespace,
		LabelSelector: selector,
	}); err != nil {
		r.log.Warn("cannot expand StatefulSet PVCs: listing them failed",
			zap.String("name", st.Name),
			zap.Error(err),
		)
		return
	}

	for template, size := range grown {
		prefix := template + "-" + st.Name + "-"
		for i := range pvcs.Items {
			pvc := &pvcs.Items[i]
			if !strings.HasPrefix(pvc.Name, prefix) {
				continue
			}
			r.expandPVC(ctx, pvc, st.Name, size)
		}
	}
}

func (r *Reconciler) expandPVC(ctx context.Context, pvc *corev1.PersistentVolumeClaim, stName string, size resource.Quantity) {
	current := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	if size.Cmp(current) <= 0 {
		return
	}
	if !r.storageClassAllowsExpansion(ctx, pvc) {
		return
	}

	patch := client.MergeFrom(pvc.DeepCopy())
	if pvc.Spec.Resources.Requests == nil {
		pvc.Spec.Resources.Requests = corev1.ResourceList{}
	}
	pvc.Spec.Resources.Requests[corev1.ResourceStorage] = size
	if err := r.client.Patch(ctx, pvc, patch); err != nil {
		r.log.Warn("expanding PVC failed; StatefulSet left as is",
			zap.String("statefulset", stName),
			zap.String("pvc", pvc.Name),
			zap.Error(err),
		)
		return
	}

	r.log.Warn("expanded StatefulSet PVC to the size the chart now asks for",
		zap.String("statefulset", stName),
		zap.String("pvc", pvc.Name),
		zap.String("from", current.String()),
		zap.String("to", size.String()),
	)
}

// storageClassAllowsExpansion reports whether the PVC's StorageClass permits
// growing a bound volume. An unknown or non-expandable StorageClass is a loud
// warning and a skip, never an error: the operator must not fail the whole
// reconcile over one volume it cannot grow.
func (r *Reconciler) storageClassAllowsExpansion(ctx context.Context, pvc *corev1.PersistentVolumeClaim) bool {
	name := ""
	if pvc.Spec.StorageClassName != nil {
		name = *pvc.Spec.StorageClassName
	}
	if name == "" {
		r.log.Warn("not expanding PVC: it names no StorageClass, so volume expansion cannot be confirmed safe",
			zap.String("pvc", pvc.Name),
		)
		return false
	}

	var reader client.Reader = r.client
	if r.apiReader != nil {
		reader = r.apiReader
	}
	var sc storagev1.StorageClass
	if err := reader.Get(ctx, types.NamespacedName{Name: name}, &sc); err != nil {
		r.log.Warn("not expanding PVC: its StorageClass could not be read",
			zap.String("pvc", pvc.Name),
			zap.String("storage_class", name),
			zap.Error(err),
		)
		return false
	}

	if sc.AllowVolumeExpansion == nil || !*sc.AllowVolumeExpansion {
		r.log.Warn("not expanding PVC: its StorageClass does not allow volume expansion; grow the volume by hand or recreate the StatefulSet",
			zap.String("pvc", pvc.Name),
			zap.String("storage_class", name),
		)
		return false
	}
	return true
}

func containsKernelHotfix(values []string) bool {
	for _, value := range values {
		if strings.Contains(value, "/hotfix") ||
			strings.Contains(value, "kernel-261.jar") ||
			strings.Contains(value, "/opt/schematic-hotfix") {
			return true
		}
	}
	return false
}

func filterHotfixVolumeMounts(mounts []corev1.VolumeMount) ([]corev1.VolumeMount, bool) {
	filtered := mounts[:0]
	removed := false
	for _, mount := range mounts {
		if strings.EqualFold(mount.Name, "kernel-hotfix") ||
			strings.Contains(strings.ToLower(mount.Name), "hotfix") ||
			mount.MountPath == "/hotfix" {
			removed = true
			continue
		}
		filtered = append(filtered, mount)
	}
	return filtered, removed
}

func filterHotfixVolumes(volumes []corev1.Volume) ([]corev1.Volume, bool) {
	filtered := volumes[:0]
	removed := false
	for _, volume := range volumes {
		if strings.EqualFold(volume.Name, "kernel-hotfix") ||
			strings.Contains(strings.ToLower(volume.Name), "hotfix") ||
			(volume.HostPath != nil && volume.HostPath.Path == "/opt/schematic-hotfix") {
			removed = true
			continue
		}
		filtered = append(filtered, volume)
	}
	return filtered, removed
}

// pruneStaleDeployments deletes Deployments in the schematic namespace that are
// managed by the chart but no longer expected (e.g. after topology scale-down).
//
// Ownership is established solely by the chart's managed-by label. There used to
// be a second gate on app.kubernetes.io/instance == releaseName, but the chart
// never applies that label, so it dropped every candidate the selector found.
func (r *Reconciler) pruneStaleDeployments(ctx context.Context, nodeCount int) error {
	expected := r.generator.ExpectedDeploymentNames(r.cfg, nodeCount)

	ns := r.namespace()

	var deployList appsv1.DeploymentList
	if err := r.client.List(ctx, &deployList, &client.ListOptions{
		Namespace:     ns,
		LabelSelector: labels.SelectorFromSet(labels.Set{helm.ManagedByLabel: helm.ManagedByValue}),
	}); err != nil {
		return fmt.Errorf("listing deployments: %w", err)
	}

	for i := range deployList.Items {
		dep := &deployList.Items[i]
		name := dep.Name
		if expected[name] {
			continue
		}
		r.log.Info("pruning stale deployment", zap.String("name", name))
		if err := r.client.Delete(ctx, dep); err != nil {
			r.log.Warn("failed to delete stale deployment", zap.String("name", name), zap.Error(err))
		}
		// Also clean up the associated Service and ConfigMap.
		svc := &corev1.Service{}
		if err := r.client.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, svc); err == nil {
			_ = r.client.Delete(ctx, svc)
		}
		cm := &corev1.ConfigMap{}
		if err := r.client.Get(ctx, types.NamespacedName{Name: name + "-config", Namespace: ns}, cm); err == nil {
			_ = r.client.Delete(ctx, cm)
		}
		// Services whose config holds private key material (kernel, gateway)
		// package it as a Secret under the same name.
		sec := &corev1.Secret{}
		if err := r.client.Get(ctx, types.NamespacedName{Name: name + "-config", Namespace: ns}, sec); err == nil {
			_ = r.client.Delete(ctx, sec)
		}
	}
	return nil
}

// stuckWaitingReasons are the container Waiting reasons that mean a pod will
// never become Ready on its own, as opposed to one that is merely starting.
var stuckWaitingReasons = map[string]bool{
	"CrashLoopBackOff":           true,
	"ImagePullBackOff":           true,
	"ErrImagePull":               true,
	"CreateContainerConfigError": true,
}

// replaceStuckOldRevisionPodsIn runs replaceStuckOldRevisionPods over every
// namespace cfg's chart runs StatefulSets in: the platform namespace and each
// tenant's, where a tenant's Stratum runs (#61). One namespace failing does
// not keep the others from being serviced.
func (r *Reconciler) replaceStuckOldRevisionPodsIn(ctx context.Context, cfg *protoOperator.Config) error {
	var errs []error
	for _, ns := range claimNamespaces(cfg) {
		if err := r.replaceStuckOldRevisionPods(ctx, ns); err != nil {
			errs = append(errs, fmt.Errorf("namespace %s: %w", ns, err))
		}
	}
	return errors.Join(errs...)
}

// replaceStuckOldRevisionPods deletes a pod in ns stuck on an old StatefulSet
// revision so the StatefulSet controller recreates it from the current one.
//
// This is Kubernetes' "forced rollback" gap (defect #15): under the
// RollingUpdate strategy, a StatefulSet never replaces a pod that is
// crash-looping on an old revision, so a fixed template is never rolled out
// past it. OrderedReady sets are stuck behind it, and so is a Parallel set
// whose maxUnavailable that pod already uses up (a tenant's one-member
// Stratum, #61). Only an unready pod off the update revision with a container
// stuck in one of stuckWaitingReasons is deleted, at most one per StatefulSet
// per reconcile; the update strategy keeps protecting the rest. The
// StatefulSets are the release's: Helm annotates them with the release's
// namespace, the platform's, wherever they run.
func (r *Reconciler) replaceStuckOldRevisionPods(ctx context.Context, ns string) error {
	// The manager's cache holds the operator's namespaces only, not a
	// tenant's: read the API server, as reportKeptClaims does.
	reader := r.apiReader
	if reader == nil {
		reader = r.client
	}
	var stList appsv1.StatefulSetList
	if err := reader.List(ctx, &stList, &client.ListOptions{Namespace: ns}); err != nil {
		return fmt.Errorf("listing statefulsets: %w", err)
	}

	for i := range stList.Items {
		st := &stList.Items[i]
		if st.Annotations[helmReleaseNameAnnotation] != releaseName || st.Annotations[helmReleaseNamespaceAnnotation] != r.namespace() {
			continue
		}
		updateRevision := st.Status.UpdateRevision
		if updateRevision == "" {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(st.Spec.Selector)
		if err != nil {
			return fmt.Errorf("statefulset %s selector: %w", st.Name, err)
		}

		var pods corev1.PodList
		if err := reader.List(ctx, &pods, &client.ListOptions{Namespace: ns, LabelSelector: selector}); err != nil {
			return fmt.Errorf("listing pods of statefulset %s: %w", st.Name, err)
		}
		for j := range pods.Items {
			pod := &pods.Items[j]
			revision := pod.Labels[appsv1.ControllerRevisionHashLabelKey]
			if revision == updateRevision || pod.DeletionTimestamp != nil || podReady(pod) || !podStuck(pod) {
				continue
			}
			r.log.Info("deleting pod stuck on an old StatefulSet revision so it is recreated from the update revision",
				zap.String("namespace", ns),
				zap.String("statefulset", st.Name),
				zap.String("pod", pod.Name),
				zap.String("old_revision", revision),
				zap.String("new_revision", updateRevision),
			)
			if err := r.client.Delete(ctx, pod); err != nil {
				return fmt.Errorf("deleting pod %s: %w", pod.Name, err)
			}
			break
		}
	}
	return nil
}

func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func podStuck(pod *corev1.Pod) bool {
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, cs := range statuses {
			if cs.State.Waiting != nil && stuckWaitingReasons[cs.State.Waiting.Reason] {
				return true
			}
		}
	}
	return false
}

// inClusterGetter implements action.RESTClientGetter using the in-cluster
// rest.Config supplied by controller-runtime.
type inClusterGetter struct {
	restCfg   *rest.Config
	mapper    apimeta.RESTMapper
	namespace string
}

func (h *inClusterGetter) ToRawKubeConfigLoader() clientcmd.ClientConfig {
	cfg := clientcmdapi.NewConfig()

	cluster := clientcmdapi.NewCluster()
	cluster.Server = h.restCfg.Host
	cluster.InsecureSkipTLSVerify = h.restCfg.TLSClientConfig.Insecure
	cluster.CertificateAuthorityData = h.restCfg.TLSClientConfig.CAData
	cfg.Clusters["in-cluster"] = cluster

	authInfo := clientcmdapi.NewAuthInfo()
	authInfo.Token = h.restCfg.BearerToken
	cfg.AuthInfos["in-cluster"] = authInfo

	ctx := clientcmdapi.NewContext()
	ctx.Cluster = "in-cluster"
	ctx.AuthInfo = "in-cluster"
	ctx.Namespace = h.namespace
	cfg.Contexts["in-cluster"] = ctx
	cfg.CurrentContext = "in-cluster"

	return clientcmd.NewDefaultClientConfig(*cfg, &clientcmd.ConfigOverrides{})
}

func (h *inClusterGetter) ToDiscoveryClient() (discovery.CachedDiscoveryInterface, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(rest.CopyConfig(h.restCfg))
	if err != nil {
		return nil, err
	}
	return memory.NewMemCacheClient(dc), nil
}

func (h *inClusterGetter) ToRESTMapper() (apimeta.RESTMapper, error) {
	return h.mapper, nil
}

func (h *inClusterGetter) ToRESTConfig() (*rest.Config, error) {
	return rest.CopyConfig(h.restCfg), nil
}
