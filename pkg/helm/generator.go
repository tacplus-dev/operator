// Package helm generates Helm chart manifests for all schematic services.
//
// The Generator produces a complete chart — Chart.yaml, values.yaml, and all
// service templates — either entirely in memory or written to an output directory.
//
// Chart structure produced:
//
//	schematic/
//	  Chart.yaml
//	  values.yaml
//	  templates/
//	    namespace.yaml
//	    _helpers.tpl
//	    kernel/
//	    gateway/       (one Deployment per gateway_nodes)
//	    eventbus/
//	    oauth/
//	    ... (optional services when enabled)
package helm

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"text/template"

	"github.com/tacplus-dev/operator/pkg/deployment"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// ManagedByLabel is the label key every generated chart resource carries, and
// ManagedByValue is the value the chart's "schematic.labels" helper applies.
//
// The value is NOT "Helm": Helm 3 sets app.kubernetes.io/managed-by only when a
// chart template asks for it, and this chart's helper hard-codes the operator's
// own name instead. Anything selecting on these resources (e.g. the reconciler's
// stale-deployment pruning) must match this value.
const (
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedByValue = "schematic-operator"
)

// NodePoolLabel is the node label that splits the cluster into a fixed core
// pool, which runs the platform, and an elastic tenant pool, which runs the
// tenant-owned dogs and grows by adding nodes. The tenant pool also carries the
// taint NodePoolLabel=TenantPool:NoSchedule so nothing but a tenant dog lands
// there and the autoscaler can empty its nodes again.
//
// Placement is rendered only when the cluster has a Ready node labelled
// CorePool (see Generate's nodePools): a cluster without labelled pools — every
// local cluster, and any cluster before its pools exist — renders exactly what
// it rendered before pools existed, rather than a fleet that cannot schedule.
//
// ServicePodLabel names the workload on every pod when pools are on. The
// per-replica Deployments' pods share no other label (each is app: <svc><i>),
// and a PodDisruptionBudget has to select all of a service's replicas.
//
// EdgePodLabel marks every replica of the service with a public port (the
// gateway), always: its one edge Service selects them all (edgeServiceYAML).
const (
	NodePoolLabel   = "tacplus.dev/pool"
	CorePool        = "core"
	TenantPool      = "tenant"
	ServicePodLabel = "tacplus.dev/service"
	EdgePodLabel    = "tacplus.dev/edge"
)

// Charts is the in-memory representation of a generated Helm chart.
// Keys are relative paths within the chart directory (e.g. "templates/kernel/deployment.yaml").
type Charts struct {
	Files map[string][]byte
}

// TagResolver resolves the image tag for a service registry image.
// The proj is the service's repository (its image is ghcr.io/tacplus-dev/<proj>)
// and svc is the service name. They are equal for every platform service.
// Returns a full image tag string, e.g. "v1.2.12-main.3" or "latest".
type TagResolver interface {
	ServiceTag(proj, svc string) string
}

// Generator builds Helm charts from an OperatorConfig.
type Generator struct {
	// series is the image series derived from the operator binary, e.g. "1-2".
	series string
	// versionLock is the MAJOR.MINOR from the operator binary, e.g. "1.2".
	versionLock string
	// resolver resolves per-service image tags. May be nil (falls back to "latest").
	resolver TagResolver
	// tenantOwned is the set of service names registry.json marks
	// (spec.service).tenant_owned. Those services are deployed once per entry
	// in Config.tenants instead of once for the whole cluster. May be nil,
	// which means every service is shared — the fleet's state today.
	tenantOwned map[string]bool
	// pinnedTenant maps a tenant-owned service name to the single tenant
	// registry.json's (spec.service).pinned_tenant pins it to. Such a service
	// gets exactly one instance, in that tenant, instead of one per entry in
	// Config.tenants. May be nil, which means no service is pinned — the
	// fleet's state today.
	pinnedTenant map[string]string
	// kernel is the kernel Config the chart's kernel runs with, for what the
	// chart must agree with it on (its member port, KernelMemberPort). May be nil,
	// which means kernel's defaults.
	kernel *protoKernel.Config
}

// WithKernelConfig returns a copy of g that renders for kernel's Config k.
func (g *Generator) WithKernelConfig(k *protoKernel.Config) *Generator {
	c := *g
	c.kernel = k
	return &c
}

// New returns a new Generator.
// series is the image series (e.g. "1-2") and versionLock is the MAJOR.MINOR
// string (e.g. "1.2"), both derived from the operator binary version at startup.
// resolver provides per-service image tag resolution; pass nil to always use "latest".
// tenantOwned names the services registry.json marks tenant_owned; pass nil for
// a fleet with no tenant-owned services.
// pinnedTenant names, per tenant-owned service, the single tenant
// registry.json's pinned_tenant pins it to; pass nil for a fleet with no
// pinned services.
func New(series, versionLock string, resolver TagResolver, tenantOwned map[string]bool, pinnedTenant map[string]string) *Generator {
	return &Generator{series: series, versionLock: versionLock, resolver: resolver, tenantOwned: tenantOwned, pinnedTenant: pinnedTenant}
}

// TenantInstanceName returns the Kubernetes object name for one tenant's
// instance of a tenant-owned service. Both the Deployment and the
// ServiceAccount carry it, and the kernel delegate for that instance points its
// kubernetes_service_accounts matcher at it.
func TenantInstanceName(svc, tenant string) string {
	return svc + "-" + tenant
}

// checkPinnedTenants fails generation when a deployed service is pinned to a
// tenant Config.tenants does not list. A pinned service has exactly one
// instance and the pin names where it lives, so an unconfigured tenant is a
// config error: rendering nothing would take the whole service out of the
// fleet silently, and rendering it into a tenant that does not exist would give
// it an identity kernel mints for nobody. An unpinned tenant-owned service
// keeps the existing behaviour — no tenants configured means no instances.
func (g *Generator) checkPinnedTenants(cfg *protoOperator.Config, topo *protoOperator.Topology) error {
	if len(g.pinnedTenant) == 0 {
		return nil
	}
	configured := make(map[string]bool, len(cfg.GetTenants()))
	for _, t := range cfg.GetTenants() {
		configured[t] = true
	}
	for _, name := range appServiceNames(topo) {
		tenant, pinned := g.pinnedTenant[name]
		if !pinned || !g.tenantOwned[name] {
			continue
		}
		if !configured[tenant] {
			return fmt.Errorf("service %q is pinned to tenant %q ((spec.service).pinned_tenant) but config.tenants does not list it: %v", name, tenant, cfg.GetTenants())
		}
	}
	return nil
}

// Generate produces the full schematic Helm chart for the given config.
// nodeCount is the number of schedulable Kubernetes nodes; it is used to
// set gateway_nodes when topology.gateway_nodes == 0.
// nodePools reports that the cluster has a core pool (see NodePoolLabel): when
// true every workload is placed on its pool and multi-replica workloads get a
// PodDisruptionBudget; when false neither is rendered.
func (g *Generator) Generate(cfg *protoOperator.Config, nodeCount int, nodePools bool) (*Charts, error) {
	topo := effectiveTopology(cfg, nodeCount)

	if err := deployment.Validate(cfg); err != nil {
		return nil, err
	}
	if err := ValidateStratumMembers(cfg); err != nil {
		return nil, err
	}
	// A deployment may not read the cluster's nodes, so it has no count to
	// derive gateway_nodes from.
	if cfg.GetDeployment() != "" && topo.GetGatewayNodes() == 0 {
		return nil, fmt.Errorf("deployment %s: topology.gateway_nodes must be set: a deployment has no rights to count the cluster's nodes", cfg.GetDeployment())
	}
	if err := g.checkPinnedTenants(cfg, topo); err != nil {
		return nil, err
	}

	charts := &Charts{Files: make(map[string][]byte)}

	if err := g.addChartYAML(charts, cfg); err != nil {
		return nil, err
	}
	if err := g.addValuesYAML(charts, cfg, topo); err != nil {
		return nil, err
	}
	if err := g.addHelpers(charts); err != nil {
		return nil, err
	}
	if err := g.addRegistrySecret(charts, cfg); err != nil {
		return nil, err
	}

	services := g.enabledServices(cfg, topo)
	// Give the gateway its public port, so addService renders its edge Service.
	port := cfg.Port
	if port == 0 {
		port = 443
	}
	for i, s := range services {
		if s.Name == "gateway" {
			services[i].Port = port
			services[i].WebAppHostPath = cfg.WebRoot
			break
		}
	}
	for _, svc := range services {
		svc.NodePool = nodePoolFor(svc, nodePools)
		if err := g.addService(charts, cfg, svc); err != nil {
			return nil, fmt.Errorf("generating %s templates: %w", svc.Name, err)
		}
	}
	for _, svc := range services {
		if svc.PigeonsRBAC {
			if err := g.addPigeonsRBAC(charts, cfg, svc); err != nil {
				return nil, fmt.Errorf("generating %s's pigeons RBAC: %w", svc.Name, err)
			}
		}
	}
	for _, svc := range services {
		if svc.Name == "kernel" {
			charts.Files["templates/kernel/networkpolicy-raft.yaml"] =
				kernelRaftNetworkPolicy(svc, KernelMemberPort(g.kernel))
		}
	}
	// The runtime test harness (D27) is rendered by the fleet layer, not by
	// this library: which harness, if any, a fleet runs is the deployment's
	// choice (Jody, 2026-10-23: operator is a library; it does not know the
	// upstream services a fleet will carry).
	manifest, err := pipelineSecretsConfigMap(services)
	if err != nil {
		return nil, fmt.Errorf("generating the pipeline secrets manifest: %w", err)
	}
	charts.Files["templates/pipeline-secrets.yaml"] = manifest

	// A deployment acts only in its own namespaces; everything cluster-scoped
	// is the cluster pipeline's (#3).
	if err := checkNoClusterScopedObjects(charts); err != nil {
		return nil, err
	}
	return charts, nil
}

// clusterScopedKinds are the kinds a chart must not carry: Kubernetes'
// cluster-scoped objects, of which a deployment may own none.
var clusterScopedKinds = map[string]bool{
	"Namespace":                        true,
	"Node":                             true,
	"PersistentVolume":                 true,
	"ClusterRole":                      true,
	"ClusterRoleBinding":               true,
	"StorageClass":                     true,
	"CSIDriver":                        true,
	"PriorityClass":                    true,
	"RuntimeClass":                     true,
	"IngressClass":                     true,
	"CustomResourceDefinition":         true,
	"APIService":                       true,
	"MutatingWebhookConfiguration":     true,
	"ValidatingWebhookConfiguration":   true,
	"ValidatingAdmissionPolicy":        true,
	"ValidatingAdmissionPolicyBinding": true,
	"CertificateSigningRequest":        true,
	"FlowSchema":                       true,
	"PriorityLevelConfiguration":       true,
}

// kindLine matches a manifest's top-level kind. Every template here writes
// kind at column 0, as a manifest's top-level field has to be.
var kindLine = regexp.MustCompile(`(?m)^kind:\s*(\S+)\s*$`)

// checkNoClusterScopedObjects fails when any template of charts declares a
// cluster-scoped kind.
func checkNoClusterScopedObjects(charts *Charts) error {
	paths := make([]string, 0, len(charts.Files))
	for path := range charts.Files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		for _, m := range kindLine.FindAllStringSubmatch(string(charts.Files[path]), -1) {
			if clusterScopedKinds[m[1]] {
				return fmt.Errorf("%s renders a %s, which is cluster-scoped: a deployment owns nothing outside its namespaces, and cluster-scoped objects are the cluster pipeline's", path, m[1])
			}
		}
	}
	return nil
}

// WriteToDisk writes charts to outputDir/schematic/.
func (g *Generator) WriteToDisk(charts *Charts, outputDir string) error {
	base := filepath.Join(outputDir, "schematic")
	for relPath, content := range charts.Files {
		full := filepath.Join(base, relPath)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(full, content, 0600); err != nil {
			return fmt.Errorf("writing %s: %w", relPath, err)
		}
		// 0600, like the kernel bootstrap configs: this tree holds the GitLab
		// registry token (templates/registry-secret.yaml) and the service configs
		// carrying kernel's and gateway's private keys (templates/<svc>/secret-N.yaml),
		// and it is routinely regenerated into an existing directory — WriteFile
		// leaves an already-present file's mode alone, so a chart rendered by an
		// older binary stays world-readable without this chmod.
		if err := os.Chmod(full, 0600); err != nil {
			return fmt.Errorf("securing %s: %w", relPath, err)
		}
		// A config that moved from a ConfigMap to a Secret leaves the old
		// template behind in an output dir generated before the move, and helm
		// would apply both — re-publishing the key material the Secret exists to
		// protect. Nothing else prunes this directory.
		if stale, ok := strings.CutSuffix(filepath.Base(relPath), ".yaml"); ok && strings.HasPrefix(stale, "secret-") {
			old := filepath.Join(filepath.Dir(full), "configmap-"+strings.TrimPrefix(stale, "secret-")+".yaml")
			if err := os.Remove(old); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("removing superseded %s: %w", old, err)
			}
		}
	}
	return nil
}

// stratumServiceName is Stratum, rendered once per tenant: one StatefulSet,
// stratum-<tenant>, in each tenant's namespace (StratumTenants).
const stratumServiceName = "stratum"

// The chart exposes Hazelcast on 5001 for every HasHazelcast service (kernel's
// convention): a Stratum member's generated member port listens there.
const stratumHazelcastPort = 5001

// StratumMemberPort is where a stratum member's generated member port listens
// (grpcconfig.member_port.listen_address): the port the chart exposes and the
// seed_members name. StratumMemberTargetPort is where Hazelcast binds on
// loopback behind it (target_address): another port than the member port's,
// which is taken on every address, and the same on every member.
const (
	StratumMemberPort       = stratumHazelcastPort
	StratumMemberTargetPort = 5701
)

// grpcHealthProbePort is the plaintext grpc.health.v1 listener the kubelet's
// gRPC probe speaks to (see the grpcProbe* helpers). It is NOT a Service port,
// so nothing else in the chart names it — but a NetworkPolicy that selects a
// pod must, because the probe arrives from the NODE address like any other
// ingress and a policy that forgets it takes the pod NotReady.
const grpcHealthProbePort = 8444

// redoServiceName is the redo service, rendered with Stratum.
const redoServiceName = "redo"

// RedoDataDir is where redo's volume is mounted, and so its
// Config.data_dir in kernel's services holder (pkg/bootstrap): one constant,
// so the two cannot disagree. It is redo's own default.
const RedoDataDir = "/var/lib/redo"

// StratumTenants are the tenants that get a Stratum of their own, in order:
// every tenant cfg lists, once, but the reserved restore tenant, and then the
// reserved people tenant when cfg does not list it. restore has none: nothing
// runs in it since redo left it for /system (Jody, 2026-11-07). people always
// has one.
func StratumTenants(cfg *protoOperator.Config) []string {
	seen := map[string]bool{deployment.RestoreTenant: true}
	var out []string
	for _, t := range append(append([]string{}, cfg.GetTenants()...), deployment.PeopleTenant) {
		if seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// maxStratumMembers is the most members a tenant's Stratum may have: the
// most seed members a bootstrap tenant carries (kernel's
// BootstrapTenant.stratum_seed_members).
const maxStratumMembers = 64

// ValidateStratumMembers refuses a topology.stratum_members below 1 (0 is
// unset, which is 1) or above maxStratumMembers.
func ValidateStratumMembers(cfg *protoOperator.Config) error {
	if n := cfg.GetTopology().GetStratumMembers(); n < 0 || n > maxStratumMembers {
		return fmt.Errorf("topology.stratum_members %d: each tenant's Stratum has 1 to %d members", n, maxStratumMembers)
	}
	return nil
}

// StratumMembers is how many members each tenant's Stratum has:
// topology.stratum_members, 1 when unset.
func StratumMembers(cfg *protoOperator.Config) int32 {
	if n := cfg.GetTopology().GetStratumMembers(); n > 0 {
		return n
	}
	return 1
}

// StratumSeedMembers is tenant's Stratum seed list: every member's member
// port, "<pod>.<headless Service>.<namespace>.svc.cluster.local:5001", in
// ordinal order, the same on every member (stratum's MemberNetwork requires
// it, and finds itself in it by its pod name). Stratum reads it from its
// tenant's StratumTenantConfig.seed_members (stratum#26), which kernel writes
// from its bootstrap tenants' stratum_seed_members at every boot (kernel#34):
// state the operator derives, not config.
//
// A StatefulSet's pods are <name>-0, <name>-1, ... and its headless Service is
// <name>, here stratum-<tenant>: NOT the stratum0 form a Deployment uses.
// Getting this wrong produces seeds that never resolve, and Hazelcast never
// forms a cluster: no error, just members that each sit alone.
func StratumSeedMembers(cfg *protoOperator.Config, tenant string) []string {
	n := StratumMembers(cfg)
	members := make([]string, 0, n)
	for i := int32(0); i < n; i++ {
		members = append(members, fmt.Sprintf("%s:%d", StratumMemberHost(cfg, tenant, i), StratumMemberPort))
	}
	return members
}

// StratumMemberHost is member i of tenant's Stratum under its headless
// Service, "<pod>.<headless Service>.<namespace>.svc.cluster.local": the name
// its seed carries, the same name BootstrapPods gives the member's
// advertise_host and listen_address.
func StratumMemberHost(cfg *protoOperator.Config, tenant string, i int32) string {
	name := TenantInstanceName(stratumServiceName, tenant)
	return deployment.ServiceHost(fmt.Sprintf("%s-%d.%s", name, i, name), deployment.TenantNamespaceOf(cfg, tenant))
}

// blobstore's two in-cluster ports, which are `Config.http_listener`'s and
// `Config.peer_listener`'s defaults in blobstore.proto. They are stated here, not
// derived: the chart has to publish them before any config is delivered, and a
// port the chart and the service disagree about is a listener nothing can reach.
//
// NEITHER IS EXPOSED OUTSIDE THE CLUSTER. The gateway holds the edge and proxies
// `/upload/` and `/b/` to the bytes port; the peer port is dialled only by the
// other blobstore pod, at its stable per-pod DNS name.
const (
	blobstoreBytesPort = 8080
	blobstorePeerPort  = 8081
)

// blobstorePeersEnv renders BLOBSTORE_PEERS: the peer-listener address of EVERY
// replica, this pod's own included, from the StatefulSet's stable per-pod DNS.
//
// The service picks itself out of the list by hostname and treats the remainder as
// its peer, so the list is deliberately complete rather than per-pod — which is
// what lets one env value serve both pods and one ConfigMap serve the StatefulSet.
//
// Delivered by env: peer wiring is deployment topology the operator already
// knows, and a second typed config path for it would only let the two disagree.
func blobstorePeersEnv(ns string, replicas int32) string {
	if replicas <= 0 {
		return ""
	}
	var peers []string
	for i := int32(0); i < replicas; i++ {
		// <pod>.<headless service>:<peer port>. A StatefulSet's pods are
		// blobstore-0, blobstore-1 and its headless Service is "blobstore" — NOT
		// the blobstore0 form a Deployment uses.
		peers = append(peers, fmt.Sprintf("%s:%d", deployment.ServiceHost(fmt.Sprintf("blobstore-%d.blobstore", i), ns), blobstorePeerPort))
	}
	return fmt.Sprintf("        - name: BLOBSTORE_PEERS\n          value: %q\n", strings.Join(peers, ","))
}

// appServiceNames returns the application's service names in sorted order, so
// chart output is deterministic. Declared here rather than imported from
// bootstrap: bootstrap depends on helm, and the reverse would be a cycle.
func appServiceNames(topo *protoOperator.Topology) []string {
	var out []string
	for name, n := range topo.GetAppServices() {
		if n > 0 {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// --- internal types ---

// namedPort is one additional in-cluster port: the container port and the name it
// is published under.
type namedPort struct {
	Name string
	Port int32
}

// secretEnvVar is one field delivered to a pod as an environment variable read
// from a Kubernetes Secret, instead of through kernel's combined config seed.
// See serviceSpec.SecretEnvVars.
type secretEnvVar struct {
	// EnvName is the variable the service reads. It is the name tacplus's
	// generated <Msg>FromEnvVar looks for — PROTO_<PROTO PATH>_<MESSAGE>_<FIELD>
	// upper-snaked — so it must be taken from the generated helper, not spelled
	// by hand here.
	EnvName string `json:"env"`
	// Key is the entry inside the Secret. One Secret per service holds every one
	// of its secret fields.
	Key string `json:"key"`
	// GitLabVariable is the GitLab CI/CD variable the deployment pipeline writes
	// into Key (D25: GitLab variable -> pipeline -> k8s Secret). The operator
	// never holds the value: it is not in crypto.yaml, helm values or the chart,
	// and the chart only references the Secret. The pipeline learns this mapping
	// from the manifest pipelineSecretsConfigMap publishes.
	GitLabVariable string `json:"gitlabVariable"`
}

type serviceSpec struct {
	Name             string
	Replicas         int32
	Image            string
	HasGRPC          bool
	HasPVC           bool
	Storage          string
	Port             int32
	WebAppHostPath   string
	HasServiceConfig bool
	HasHazelcast     bool
	ListenPort       int32 // gRPC listen port: 5000 for Java (kernel), 8443 for Rust/Tacplus
	// NodeModes, if non-nil, sets NODE_MODE env var per replica.
	// Index i maps to replica i; if shorter than Replicas, remaining default to "alpha".
	NodeModes []string
	// ExtraEnvVars, if non-empty, is appended to the env block in the Deployment.
	// Each entry should be a fully-formed YAML env var block (name + value lines).
	ExtraEnvVars string
	// ExtraPort, if non-zero, adds an additional named port to the ClusterIP Service.
	// ExtraPortName is the port name used in the Service spec (required when ExtraPort != 0).
	ExtraPort     int32
	ExtraPortName string
	// NamedPorts are additional container ports, each also published on this
	// service's ClusterIP Service and — for a StatefulSet — on its headless
	// Service, which is what makes a port reachable at a pod's stable DNS name.
	//
	// IN-CLUSTER ONLY, every one of them: nothing here reaches the edge Service.
	// Added for blobstore, which needs two (its byte listener, which the
	// gateway proxies, and its peer listener, which only the other pod dials).
	NamedPorts []namedPort
	// SkipProbes, if true, omits the readiness and liveness probes from the Deployment.
	// Use for services that do not expose a health-check endpoint.
	SkipProbes bool
	// ServiceAccountName, if non-empty, creates and uses a dedicated service account.
	ServiceAccountName string
	// AutomountServiceAccountToken, when set, controls ambient Kubernetes token automounting.
	AutomountServiceAccountToken *bool
	// ServiceAccountTokenProjections mounts explicit projected Kubernetes tokens.
	ServiceAccountTokenProjections []*serviceAccountTokenProjection
	// PigeonsRBAC grants the service account the namespaces pigeons run in,
	// its tenants' (addPigeonsRBAC): Jobs and their Secrets, and the Pods they
	// run. Set on the coop, the fleet's one door to pigeons.
	PigeonsRBAC bool
	// IsStatefulSet, if true, generates a StatefulSet with headless Service and
	// volumeClaimTemplates instead of per-replica Deployments with separate PVCs.
	// Used for kernel where stable pod identity and PVC lifecycle are required.
	IsStatefulSet bool
	// OrderedReady, if true, renders the StatefulSet with podManagementPolicy
	// OrderedReady instead of Parallel, so pod N+1 is not created until pod N is
	// Running and Ready. Set on kernel: its state lives only in memory,
	// replicated between members, and Parallel brought every missing kernel pod
	// up at once with no member holding state (the 0→3 scale, 2026-09-23).
	// Rolling updates are one pod at a time under either policy.
	OrderedReady bool
	// ConfigHasKeyMaterial, if true, packages the service's generated config as
	// a Secret instead of a ConfigMap. Two configs embed private keys: kernel's
	// per-node config (node TLS key, node signing CA key, and the gateway
	// external TLS key it serves) and gateway's (the external TLS key). A ConfigMap is not secret storage —
	// no encryption at rest, and readable by anything holding configmap get.
	ConfigHasKeyMaterial bool
	// SecretEnvVars are configuration fields that MUST NOT travel in kernel's
	// combined seed, delivered to the pod as environment variables sourced from
	// a per-service Kubernetes Secret this generator renders.
	//
	// WHY THIS EXISTS. Everything on a service's Config message reaches the pod
	// through kernel: the operator fills kernelConfig.Configs.<svc>_config and
	// kernel republishes it to that service's ConfigState. That seed is ONE blob
	// carrying every service's Config, so a signing secret on a Config message is
	// a signing secret every config-holder in the fleet can read — which is how
	// blobstore's upload-token key leaked
	// (looper/schematic/decisions/blobstore-rev22-defects-2026-09-27.md).
	//
	// ConfigHasKeyMaterial is NOT the same thing and does not solve this: it only
	// decides whether the pod's own bootstrap config is packaged as a Secret
	// rather than a ConfigMap. The seed copy exists either way.
	//
	// A field declared here lives on its own message (oauth.Secrets, not
	// oauth.Config), so the seed has nowhere to put it, and the value moves
	// GitLab CI/CD variable -> pipeline-written k8s Secret -> pod env and nowhere
	// else (D25). The chart references the Secret and never renders it. EnvName is
	// the name tacplus's generated <Msg>FromEnvVar reads, so it is derived from
	// the proto package and message, never invented here.
	SecretEnvVars []secretEnvVar
	// KernelBootstrap marks kernel, whose bootstrap is a kernel.Config, not
	// the chassis' grpcconfig.Config every other pod reads: it has no
	// advertise_host or instance_id, and kernel registers its own address.
	// BootstrapPods leaves its pods out.
	//
	// Every workload reads one config per replica (configValueKey): kernel's
	// replicas carry distinct TLS certificates (the bundle supplies them as
	// bootstrap0..N), and every other pod's bootstrap names the host that pod
	// advertises (BootstrapPods). A single config per service once made
	// stratum's configmaps reference .Values.stratum0.config, which nothing
	// populated, so all three pods started with an empty config and died with
	// "data is null or empty": the keys the chart reads and the keys the
	// bundle supplies come from the same list.
	KernelBootstrap bool
	// ConfigOverrideMount, if true, mounts the optional ConfigMap
	// kernelConfigOverrideConfigMap at kernelConfigOverrideDir: the runtime write
	// path for a service's Config (kernel.proto ConfigOverride; kernel's
	// Config.config_override_path defaults to a file in that directory). Kernel
	// only. The chart references the ConfigMap and never renders it — the data
	// gate's kill switches (platform/ops/datagate/killswitch.sh) write it, so helm
	// must not own it — and it is in no checksum annotation, so a flip never rolls
	// kernel. A whole-directory mount, not subPath, so the kubelet updates the
	// file in place.
	ConfigOverrideMount bool
	// TenantInstance marks one tenant's instance of a tenant-owned service
	// ("<svc>-<tenant>"), pinned or not. It decides the instance's pool.
	TenantInstance bool
	// Tenant is the tenant a TenantInstance belongs to.
	Tenant string
	// Namespace, if non-empty, is the namespace every object of this workload
	// lands in: a tenant instance's tenant namespace in a deployment. Empty is
	// the chart's one namespace, .Values.global.namespace (see nsRef).
	Namespace string
	// StorageClass names the StorageClass of the PVC's claim. Empty: the claim
	// names none and the cluster's default class applies. Set on redo only.
	StorageClass string
	// DataMountPath is where the PVC is mounted. Empty: /app/data.
	DataMountPath string
	// NodePool, if non-empty, is the pool (CorePool or TenantPool) the workload
	// is placed on. Generate sets it, and only when the cluster has pools.
	NodePool string
	// ZoneSpread asks the scheduler to spread the workload's pods across
	// availability zones (zoneSpreadLines). Set on each tenant's Stratum.
	ZoneSpread bool
	// LongStartup gives the workload schematic.startupProbeStratum's longer
	// startup budget instead of the shared one. Set on each tenant's Stratum.
	LongStartup bool
	// AdvertisesHostname marks a service on tacplus's Rust chassis, whose
	// health advertises $HOSTNAME, not SERVICE_ADVERTISE_HOST: the chart sets
	// its HOSTNAME to the same FQDN (advertiseHostEnvLine). Never on a service
	// that reads HOSTNAME as its pod name (kernel, stratum, eventbus, blobstore).
	AdvertisesHostname bool
	// Resource limits/requests. Every service should have these set —
	// without them, runtimes (JVM, Go, Rust async runtimes) make assumptions
	// based on host RAM that don't hold inside a container, and you end up
	// over-committing the node. Sizing each service properly is the
	// developer/operator's responsibility regardless of language.
	MemRequest string
	MemLimit   string
	CpuRequest string
	CpuLimit   string
	// JavaHeap, if non-empty, emits `JDK_JAVA_OPTIONS=-Xmx<heap> -Xms<heap>`.
	// Tells the JVM what max heap to use. Independent of MemLimit; should be
	// set lower than MemLimit to leave room for non-heap memory (metaspace,
	// direct buffers, code cache, threads).
	JavaHeap string
	// JavaHeapMin, if non-empty, sets -Xms independently of -Xmx.
	//
	// Xms == Xmx is a latency choice for a service with a large steady-state
	// heap: it pre-commits and avoids growth pauses. For a service that is
	// mostly idle it is pure waste — the JVM reserves memory the node could give
	// to another pod, and RSS then reports the reservation rather than the live
	// set, which makes the heap look "used" when measuring. Kernel showed
	// 1175Mi RSS against -Xms1g while doing almost nothing.
	JavaHeapMin string
	// GoMemLimit, if non-empty, sets the GOMEMLIMIT env var (Go 1.19+) — Go's
	// soft memory target. Set lower than MemLimit (commonly ~80%) so Go's GC
	// triggers before the kernel OOM-killer fires. Same role as JavaHeap for
	// the Go runtime.
	GoMemLimit string
}

type serviceAccountTokenProjection struct {
	VolumeName        string
	MountPath         string
	TokenPath         string
	Audience          string
	ExpirationSeconds int32
	IncludeKubeRootCA bool
	IncludeNamespace  bool
}

func serviceAccountLine(svc serviceSpec) string {
	if svc.ServiceAccountName == "" {
		return ""
	}
	return fmt.Sprintf("      serviceAccountName: %s", svc.ServiceAccountName)
}

// pvcFsGroupNonRoot is the uid/gid the distroless `nonroot` user runs as. A
// freshly provisioned PersistentVolume is owned by root:root with mode 0755, so
// a container that does not run as root cannot create anything inside it. The
// kubelet applies fsGroup by recursively chgrp'ing the volume to this gid and
// adding g+w, which fixes the non-root case without taking anything away from a
// container that DOES run as root.
const pvcFsGroupNonRoot = 65532

// spreadAcrossNodesLines asks the scheduler to place replicas of a service on
// DIFFERENT nodes.
//
// Preferred, not required: with more replicas than nodes — or on a single-node
// dev cluster — a required rule leaves pods Pending forever, which is a worse
// failure than co-location. Redundancy that cannot schedule is not redundancy.
//
// This matters for the services we run one-per-node for availability: three
// kernels stacked on one node survive nothing, and the Hazelcast members would
// share a fate they are supposed to be independent of.
func spreadAcrossNodesLines(svc serviceSpec) string {
	if svc.Replicas < 2 {
		return ""
	}
	return fmt.Sprintf(`      affinity:
        podAntiAffinity:
          preferredDuringSchedulingIgnoredDuringExecution:
          - weight: 100
            podAffinityTerm:
              topologyKey: kubernetes.io/hostname
              labelSelector:
                matchLabels:
                  app: %s
`, svc.Name)
}

// zoneSpreadLines asks the scheduler to spread svc's pods across availability
// zones, so a zone's loss takes at most its share of a tenant's Stratum.
//
// ScheduleAnyway, not DoNotSchedule: a one-zone cluster (the tacplus cluster
// is, today) or a zone without room must still schedule every member. The
// zone comes from the nodes' topology.kubernetes.io/zone label, which the
// scheduler reads; the pod is told nothing, and the chart needs no rights to
// read nodes.
func zoneSpreadLines(svc serviceSpec) string {
	if !svc.ZoneSpread || svc.Replicas < 2 {
		return ""
	}
	return fmt.Sprintf(`      topologySpreadConstraints:
      - maxSkew: 1
        topologyKey: topology.kubernetes.io/zone
        whenUnsatisfiable: ScheduleAnyway
        labelSelector:
          matchLabels:
            app: %s
`, svc.Name)
}

// Toleration is one toleration of a pod's, its operator and effect spelled as
// Kubernetes spells them (Equal, NoSchedule).
type Toleration struct {
	Key      string
	Operator string
	Value    string
	Effect   string
}

// Scheduling is where a workload's pods may run: the taints they tolerate and
// the pool they are pinned to. It is the one source of a pod's placement: the
// Deployments and StatefulSets render it (schedulingLines), and the coop is
// told a tenant workload's (TenantScheduling) for the pigeon Jobs it creates
// at run time (tacplus-dev/operator#89, tacplus-dev/coop#35), so the two
// cannot drift. Multi-replica anti-affinity (spreadAcrossNodesLines) is not
// part of it: it spreads replicas, and a Job's single pod has none.
type Scheduling struct {
	Tolerations []Toleration
	// NodeSelector is empty without pools, else NodePoolLabel: the pool.
	NodeSelector map[string]string
}

// archToleration is the toleration every workload needs to land on an Arm
// node.
//
// The whole fleet is arm64 by design (control/GKE.md: t2a Spot nodes), and GKE
// taints Arm nodes `kubernetes.io/arch=arm64:NoSchedule`. Without a matching
// toleration nothing schedules — which is invisible until a node is REPLACED,
// because an existing pod keeps running on a node that gains a NoSchedule taint.
//
// That is exactly how it surfaced: a Spot preemption replaced the node, the new
// one carried the taint, and 14 of 15 pods went Pending with "1 node(s) had
// untolerated taint(s)" while the node sat at 25% CPU. The one pod that kept
// running was cert-manager's acme-solver, which ships this toleration itself.
var archToleration = Toleration{Key: "kubernetes.io/arch", Operator: "Equal", Value: "arm64", Effect: "NoSchedule"}

// nodePoolFor is the pool svc is placed on (see NodePoolLabel): none without
// pools, else the tenant pool for a tenant instance and the core pool for
// everything else.
func nodePoolFor(svc serviceSpec, nodePools bool) string {
	if !nodePools {
		return ""
	}
	if svc.TenantInstance {
		return TenantPool
	}
	return CorePool
}

// workloadScheduling is svc's Scheduling: the arch toleration always; on a
// pool (svc.NodePool), a selector for it, and on the tenant pool a toleration
// of that pool's taint too.
func workloadScheduling(svc serviceSpec) Scheduling {
	s := Scheduling{Tolerations: []Toleration{archToleration}}
	if svc.NodePool == "" {
		return s
	}
	if svc.NodePool == TenantPool {
		s.Tolerations = append(s.Tolerations, Toleration{Key: NodePoolLabel, Operator: "Equal", Value: TenantPool, Effect: "NoSchedule"})
	}
	s.NodeSelector = map[string]string{NodePoolLabel: svc.NodePool}
	return s
}

// TenantScheduling is the Scheduling of a tenant instance's pods in a chart
// Generate renders with nodePools: what a pigeon Job's pod gets, since a
// pigeon is a tenant's workload.
func TenantScheduling(nodePools bool) Scheduling {
	svc := serviceSpec{TenantInstance: true}
	svc.NodePool = nodePoolFor(svc, nodePools)
	return workloadScheduling(svc)
}

// schedulingLines renders svc's Scheduling into its pod template's spec.
func schedulingLines(svc serviceSpec) string {
	s := workloadScheduling(svc)
	var b strings.Builder
	b.WriteString("      tolerations:\n")
	for _, t := range s.Tolerations {
		fmt.Fprintf(&b, `      - key: %s
        operator: %s
        value: %s
        effect: %s
`, t.Key, t.Operator, t.Value, t.Effect)
	}
	if len(s.NodeSelector) > 0 {
		b.WriteString("      nodeSelector:\n")
		for _, k := range slices.Sorted(maps.Keys(s.NodeSelector)) {
			fmt.Fprintf(&b, "        %s: %s\n", k, s.NodeSelector[k])
		}
	}
	return b.String()
}

// servicePodLabelLine renders the ServicePodLabel pod-template label that the
// workload's PodDisruptionBudget selects on.
func servicePodLabelLine(svc serviceSpec) string {
	if svc.NodePool == "" {
		return ""
	}
	return fmt.Sprintf("        %s: %s\n", ServicePodLabel, svc.Name)
}

// edgePodLabelLine renders the EdgePodLabel pod-template label that the
// service's edge Service selects on, for a service with a public port.
func edgePodLabelLine(svc serviceSpec) string {
	if svc.Port == 0 {
		return ""
	}
	return fmt.Sprintf("        %s: %s\n", EdgePodLabel, svc.Name)
}

// podDisruptionBudget lets a voluntary disruption — a node drain for a pool
// upgrade, or the autoscaler emptying a tenant node — take at most one of the
// workload's pods at a time. A single-replica workload gets none: a budget of
// one unavailable out of one is no budget, and anything stricter would make its
// node undrainable.
func podDisruptionBudget(svc serviceSpec) []byte {
	if svc.NodePool == "" || svc.Replicas < 2 {
		return nil
	}
	return []byte(fmt.Sprintf(`apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: %s
  namespace: %s
  labels:
    {{- include "schematic.labels" . | nindent 4 }}
spec:
  maxUnavailable: 1
  selector:
    matchLabels:
      %s: %s
`, svc.Name, nsRef(svc), ServicePodLabel, svc.Name))
}

// pvcFsGroupLines renders the pod securityContext for a service with a PVC.
//
// Without it, eventbus -- distroless java, USER nonroot -- could not create
// /app/data/__cluster_metadata-0 and its embedded Kafka broker failed to format
// KRaft storage on every attempt, forever. It was on retry 131 when this was
// found. Nothing surfaced: the pod's probes only check that the gRPC port
// answers, so it reported Ready the whole time while every consumer in the
// fleet sat on "Kafka not yet initialized".
//
// The image's own Dockerfile pre-chowns /var/lib/eventbus/data for 65532, which
// looks like the fix is already in place -- but this template mounts the claim
// at /app/data, a path the image never prepared. Doing it here rather than in
// each Dockerfile keeps the guarantee attached to the thing that decides the
// mount path.
func pvcFsGroupLines(svc serviceSpec) string {
	if !svc.HasPVC {
		return ""
	}
	return fmt.Sprintf("      securityContext:\n        fsGroup: %d\n", pvcFsGroupNonRoot)
}

func podServiceAccountLines(svc serviceSpec) string {
	var b bytes.Buffer
	if line := serviceAccountLine(svc); line != "" {
		b.WriteString(line)
		b.WriteString("\n")
	}
	b.WriteString(automountServiceAccountTokenLine(svc))
	return b.String()
}

// imagePullSecretsLines names the chart's pull secret on svc's pods, but only
// where the chart puts it: templates/registry-secret.yaml lands in the chart's
// namespace, never in a tenant's, so a tenant instance naming it named a
// Secret its namespace never has (FailedToRetrieveImagePullSecret on every
// tenant pod, #61).
func imagePullSecretsLines(svc serviceSpec) string {
	if svc.Namespace != "" {
		return ""
	}
	return "      {{- include \"schematic.imagePullSecrets\" . | nindent 6 }}\n"
}

// advertiseHostEnvLine tells the chassis the host its health advertises
// (SERVICE_ADVERTISE_HOST): left to itself a Go service advertises its
// os.Hostname(), and kernel refuses a host that is neither an IP address nor
// an FQDN, which a pod's hostname is not: every tenant service crash-looped at
// its first health publish (#61). host is the cluster FQDN the pod is reached
// at, the form every endpoint the operator writes takes.
//
// A service on tacplus's Rust chassis (AdvertisesHostname) reads no
// SERVICE_ADVERTISE_HOST: its health advertises $HOSTNAME, and it binds its
// listen_address, so the FQDN cannot go there. Its HOSTNAME is the same host:
// redo advertised its bare redo-0, which no tenant namespace resolves, and
// every tenant Stratum failed to reach it (seatrials deploy Z, #61).
//
// A chassis generated by tacplus since tacplus#1061 reads neither variable: it
// advertises its bootstrap's advertise_host, which carries the same host
// (BootstrapPods). The variables stay for the images built before it, until
// every image is on the new chassis (operator#17).
func advertiseHostEnvLine(svc serviceSpec, host string) string {
	line := fmt.Sprintf("        - name: SERVICE_ADVERTISE_HOST\n          value: %s\n", host)
	if svc.AdvertisesHostname {
		line += fmt.Sprintf("        - name: HOSTNAME\n          value: %s\n", host)
	}
	return line
}

// configSelectResources are the StatefulSet init container's requests and
// limits. A tenant namespace's ResourceQuota (deploymentproxy's) holds
// requests.cpu, requests.memory and limits.memory, so the API server refuses a
// pod with any container that leaves one unset: without these no tenant
// Stratum pod was ever created (#61). It copies one file.
const configSelectResources = `        resources:
          requests:
            cpu: 10m
            memory: 16Mi
          limits:
            memory: 32Mi
`

func automountServiceAccountTokenLine(svc serviceSpec) string {
	if svc.AutomountServiceAccountToken == nil {
		return ""
	}
	return fmt.Sprintf("      automountServiceAccountToken: %t\n", *svc.AutomountServiceAccountToken)
}

func projectedServiceAccountTokenMount(svc serviceSpec) string {
	var b bytes.Buffer
	for _, proj := range serviceAccountTokenProjections(svc) {
		if proj == nil {
			continue
		}
		b.WriteString(fmt.Sprintf(`        - name: %s
          mountPath: %s
          readOnly: true
`, proj.VolumeName, proj.MountPath))
	}
	return b.String()
}

func projectedServiceAccountTokenVolume(svc serviceSpec) string {
	var b bytes.Buffer
	for _, proj := range serviceAccountTokenProjections(svc) {
		if proj == nil {
			continue
		}
		b.WriteString(projectedServiceAccountTokenProjectionVolume(proj))
	}
	return b.String()
}

func serviceAccountTokenProjections(svc serviceSpec) []*serviceAccountTokenProjection {
	return svc.ServiceAccountTokenProjections
}

func projectedServiceAccountTokenProjectionVolume(proj *serviceAccountTokenProjection) string {
	if proj == nil {
		return ""
	}
	tokenPath := proj.TokenPath
	if tokenPath == "" {
		tokenPath = "token"
	}
	expirationSeconds := proj.ExpirationSeconds
	if expirationSeconds <= 0 {
		expirationSeconds = 3600
	}
	var b bytes.Buffer
	b.WriteString(fmt.Sprintf(`      - name: %s
        projected:
          defaultMode: 0444
          sources:
          - serviceAccountToken:
              path: %s
`, proj.VolumeName, tokenPath))
	if proj.Audience != "" {
		b.WriteString(fmt.Sprintf("              audience: %s\n", proj.Audience))
	}
	b.WriteString(fmt.Sprintf("              expirationSeconds: %d\n", expirationSeconds))
	if proj.IncludeKubeRootCA {
		b.WriteString(`          - configMap:
              name: kube-root-ca.crt
              items:
              - key: ca.crt
                path: ca.crt
`)
	}
	if proj.IncludeNamespace {
		b.WriteString(`          - downwardAPI:
              items:
              - path: namespace
                fieldRef:
                  fieldPath: metadata.namespace
`)
	}
	return b.String()
}

// resourcesBlock returns the YAML `resources:` block for a container, indented
// to match position inside a containers[].* entry. Empty string if no fields set.
func resourcesBlock(svc serviceSpec) string {
	if svc.MemRequest == "" && svc.MemLimit == "" && svc.CpuRequest == "" && svc.CpuLimit == "" {
		return ""
	}
	var b bytes.Buffer
	b.WriteString("        resources:\n")
	if svc.MemRequest != "" || svc.CpuRequest != "" {
		b.WriteString("          requests:\n")
		if svc.MemRequest != "" {
			b.WriteString(fmt.Sprintf("            memory: %s\n", svc.MemRequest))
		}
		if svc.CpuRequest != "" {
			b.WriteString(fmt.Sprintf("            cpu: %s\n", svc.CpuRequest))
		}
	}
	if svc.MemLimit != "" || svc.CpuLimit != "" {
		b.WriteString("          limits:\n")
		if svc.MemLimit != "" {
			b.WriteString(fmt.Sprintf("            memory: %s\n", svc.MemLimit))
		}
		if svc.CpuLimit != "" {
			b.WriteString(fmt.Sprintf("            cpu: %s\n", svc.CpuLimit))
		}
	}
	return b.String()
}

// javaOptsEnv returns a YAML env-var snippet that sets JDK_JAVA_OPTIONS, which
// the `java` binary reads directly (JEP 245, Java 9+) — works regardless of
// how the container's entrypoint invokes the JVM. Empty string if JavaHeap
// is not set. UseContainerSupport is the default on modern JDKs but set
// explicitly for safety.
func javaOptsEnv(svc serviceSpec) string {
	if svc.JavaHeap == "" {
		return ""
	}
	min := svc.JavaHeapMin
	if min == "" {
		min = svc.JavaHeap
	}
	return fmt.Sprintf("        - name: JDK_JAVA_OPTIONS\n          value: \"-Xmx%s -Xms%s -XX:+UseContainerSupport\"\n", svc.JavaHeap, min)
}

// goMemLimitEnv returns a YAML env-var snippet that sets GOMEMLIMIT for Go
// services. Empty string if GoMemLimit is not set.
func goMemLimitEnv(svc serviceSpec) string {
	if svc.GoMemLimit == "" {
		return ""
	}
	return fmt.Sprintf("        - name: GOMEMLIMIT\n          value: \"%s\"\n", svc.GoMemLimit)
}

func falsePtr() *bool {
	v := false
	return &v
}

const (
	kernelServiceTokenMountPath = "/var/run/secrets/schematic/kernel"
	kernelServiceTokenFile      = kernelServiceTokenMountPath + "/token"
)

// KernelServiceTokenFile is the projected kernel token a kernel-authenticated
// pod reads, the operator's own included (helm/templates/deployment.yaml).
const KernelServiceTokenFile = kernelServiceTokenFile

func kernelTokenAudience() string {
	return "schematic-kernel"
}

// kernelTokenVolumeName is the projected-token volume withKernelServiceAuth
// adds. Carrying it is what makes a serviceSpec kernel-authenticated, so it is
// also how KernelAuthServiceNames recognises one.
const kernelTokenVolumeName = "kernel-token"

func withKernelServiceAuth(svc serviceSpec) serviceSpec {
	if svc.ServiceAccountName == "" {
		svc.ServiceAccountName = svc.Name
	}
	if svc.AutomountServiceAccountToken == nil {
		svc.AutomountServiceAccountToken = falsePtr()
	}
	svc.ServiceAccountTokenProjections = append(svc.ServiceAccountTokenProjections, &serviceAccountTokenProjection{
		VolumeName:        kernelTokenVolumeName,
		MountPath:         kernelServiceTokenMountPath,
		TokenPath:         "token",
		Audience:          kernelTokenAudience(),
		ExpirationSeconds: 3600,
	})
	svc.ExtraEnvVars += fmt.Sprintf(`        - name: KERNEL_K8S_TOKEN_FILE
          value: %s
`, kernelServiceTokenFile)
	return svc
}

func effectiveTopology(cfg *protoOperator.Config, nodeCount int) *protoOperator.Topology {
	t := cfg.GetTopology()
	if t == nil {
		t = &protoOperator.Topology{}
	}
	if t.GatewayNodes == 0 && nodeCount > 0 {
		t = cloneTopology(t)
		// Clamped so the conversion cannot wrap; gosec's range analysis
		// recognises this form (not min()) as bounding the value.
		if nodeCount > math.MaxInt32 {
			nodeCount = math.MaxInt32
		}
		t.GatewayNodes = int32(nodeCount)
	}
	return t
}

func cloneTopology(t *protoOperator.Topology) *protoOperator.Topology {
	return &protoOperator.Topology{
		KernelNodes:    t.KernelNodes,
		EventbusNodes:  t.EventbusNodes,
		GatewayNodes:   t.GatewayNodes,
		OauthNodes:     t.OauthNodes,
		OpaNodes:       t.OpaNodes,
		StratumMembers: t.StratumMembers,
		EchoNodes:      t.EchoNodes,
		MessagingNodes: t.MessagingNodes,
		MailboxNodes:   t.MailboxNodes,
		BlobstoreNodes: t.BlobstoreNodes,
		// Carry the app's services. A field-by-field clone silently drops
		// anything added later — which is the failure mode a fixed-field message
		// invites, and it dropped app_services on the first attempt. It dropped
		// blobstore_nodes on this one too, so the warning is doing its job as a
		// warning and not as a fix: a `proto.Clone` here would end the class, and
		// changing it is outside what this change is for.
		AppServices: t.AppServices,
	}
}

// timedbNodeModes / graphdbNodeModes lived here. Both went with the
// timedb/graphdb boneyard on 2026-08-25 (BIG GOAL 3, first move #1). The generic
// serviceSpec.NodeModes plumbing they fed is left in place but now has no caller
// — noted rather than removed, since it is not this change's business.

func (g *Generator) imageRef(cfg *protoOperator.Config, svc string) string {
	return g.imageRefProj(cfg, svc, svc)
}

// imageRefProj builds an image reference for the image proj's release
// publishes, ghcr.io/tacplus-dev/<proj> (tacplus-dev/tacplus#180). A digest in
// cfg.image_digests for proj replaces the tag: <repository>@<digest>.
func (g *Generator) imageRefProj(cfg *protoOperator.Config, proj, svc string) string {
	var repo, tag string
	// Local-images mode (SCHEMATIC_LOCAL_IMAGES): reference locally-built images
	// (schematic/<proj>:local) instead of the released images. Used for local
	// docker-desktop clusters where k8s shares the docker daemon, so
	// IfNotPresent resolves the local tag without a registry.
	if v := os.Getenv("SCHEMATIC_LOCAL_IMAGES"); v != "" {
		// A value containing a host (slash/colon) is a registry prefix, e.g.
		// SCHEMATIC_LOCAL_IMAGES=localhost:5001 -> localhost:5001/schematic/<proj>:local.
		// Any other non-empty value uses the bare local tag (shared image store).
		if strings.ContainsAny(v, "/:") {
			repo = fmt.Sprintf("%s/schematic/%s", v, proj)
		} else {
			repo = fmt.Sprintf("schematic/%s", proj)
		}
		tag = "local"
	} else {
		repo = "ghcr.io/tacplus-dev/" + proj
		tag = g.resolveTag(proj, svc)
	}
	if digest := cfg.GetImageDigests()[proj]; digest != "" {
		return repo + "@" + digest
	}
	return repo + ":" + tag
}

// resolveTag returns the image tag for a service via the resolver,
// falling back to "latest" if the resolver is nil or returns empty.
func (g *Generator) resolveTag(proj, svc string) string {
	if g.resolver != nil {
		if tag := g.resolver.ServiceTag(proj, svc); tag != "" {
			return tag
		}
	}
	return "latest"
}

func (g *Generator) enabledServices(cfg *protoOperator.Config, topo *protoOperator.Topology) []serviceSpec {
	opt := cfg.GetOptionalServices()
	platformNS := deployment.PlatformNamespace(cfg)
	// tenantNamespace is where one tenant's instance runs: its own namespace in
	// a deployment, the one namespace otherwise (rendered from values.yaml).
	tenantNamespace := func(tenant string) string {
		if cfg.GetDeployment() == "" {
			return ""
		}
		return deployment.TenantNamespaceOf(cfg, tenant)
	}

	// Core always-on services.
	// Resource defaults below are starting points. Memory sizing is a
	// per-service responsibility — Java services get JavaHeap, Go services
	// get GoMemLimit, all set lower than MemLimit to leave room for non-GC-
	// managed memory. Tune as each service's working set grows.
	// Notable workloads:
	//   - stratum: in-memory DB with in-memory result sets — needs to grow
	//     with event volume; today's 2Gi limit is the starting point.
	//   - eventbus: embedded Kafka broker — heap usage scales with topic
	//     count + replication settings.
	// No volume below 4Gi: Hyperdisk Balanced, the only disk C4A (Axion) nodes
	// attach, has that minimum, and a smaller claim is never provisioned
	// (seatrials, 2026-11-26: kernel's and eventbus's 2Gi claims waited for good
	// while stratum's 5Gi bound). TestNoVolumeBelowHyperdiskMinimum holds it.
	svcs := []serviceSpec{
		{Name: "kernel", Replicas: topo.KernelNodes, Image: g.imageRef(cfg, "kernel"), HasGRPC: true, HasPVC: true, Storage: "4Gi", HasHazelcast: true, ListenPort: 5000, IsStatefulSet: true, OrderedReady: true, KernelBootstrap: true, ConfigHasKeyMaterial: true,
			ConfigOverrideMount: true,
			// kernel's peers dial its member port at its pod's stable DNS name
			// (tacplus-dev/kernel#42).
			NamedPorts:                   []namedPort{{Name: "member", Port: KernelMemberPort(g.kernel)}},
			ServiceAccountName:           "kernel",
			AutomountServiceAccountToken: falsePtr(),
			ServiceAccountTokenProjections: []*serviceAccountTokenProjection{
				{
					VolumeName:        "kubernetes-api-token",
					MountPath:         "/var/run/secrets/kubernetes.io/serviceaccount",
					TokenPath:         "token",
					ExpirationSeconds: 3600,
					IncludeKubeRootCA: true,
					IncludeNamespace:  true,
				},
			},
			ExtraEnvVars: fmt.Sprintf(`        - name: KERNEL_K8S_TOKEN_AUDIENCE
          value: %s
`, kernelTokenAudience()),
			MemRequest: "384Mi", MemLimit: "1Gi", CpuRequest: "250m", JavaHeap: "512m", JavaHeapMin: "128m"},
		withKernelServiceAuth(serviceSpec{Name: "eventbus", Replicas: topo.EventbusNodes, Image: g.imageRef(cfg, "eventbus"), HasGRPC: true, HasPVC: true, Storage: "4Gi", ListenPort: 8443,
			// Measured 2026-09-19 on the live fleet: ~30m steady. 250m reserved
			// 8x what it used and, with three fleets' worth of 250m Java pods,
			// left the 2-vCPU nodes at 99% requested while 6% busy.
			MemRequest: "1Gi", MemLimit: "2Gi", CpuRequest: "100m", JavaHeap: "1g", JavaHeapMin: "128m"}),
		withKernelServiceAuth(serviceSpec{Name: "gateway", Replicas: topo.GatewayNodes, Image: g.imageRef(cfg, "gateway"), HasGRPC: true, ListenPort: 8443, ConfigHasKeyMaterial: true, AdvertisesHostname: true,
			MemRequest: "128Mi", MemLimit: "512Mi", CpuRequest: "100m"}),
		withKernelServiceAuth(serviceSpec{Name: "opa", Replicas: topo.OpaNodes, Image: g.imageRef(cfg, "opa"), HasGRPC: true, ListenPort: 8443,
			MemRequest: "128Mi", MemLimit: "512Mi", CpuRequest: "50m"}),
	}

	// Stratum, once per tenant (StratumTenants): each tenant's own Hazelcast
	// cluster, in memory, in the tenant's namespace, with the tenant's identity
	// (spiffe://<td>/tenants/<tid>/services/stratum, its delegate /tenants/<t>).
	// Durability is the redo service below, not a volume: no PVC, no writers or
	// search members (tacplus-dev/roadmap decisions/stratum-per-tenant-2026-10-25.md).
	//
	// A StatefulSet with a headless Service, like kernel, because the members
	// find each other at stable per-pod DNS (StratumSeedMembers). As a
	// Deployment behind a plain ClusterIP they could not, and several replicas
	// would each form their OWN cluster of size one. Their member port (5001)
	// admits only a member of the same tenant's Stratum (stratum#17): no
	// NetworkPolicy, as for every authenticated port (#24).
	//
	// Spread across zones (ZoneSpread). Zone-aware backups (STRATUM_ZONE) are
	// not rendered: a pod's zone is not in the uni-config, and env comes from it
	// (Jody, 2026-11-03, on #2).
	members := StratumMembers(cfg)
	for _, tenant := range StratumTenants(cfg) {
		svcs = append(svcs, withKernelServiceAuth(serviceSpec{
			Name: TenantInstanceName(stratumServiceName, tenant), Replicas: members, Image: g.imageRef(cfg, stratumServiceName),
			TenantInstance: true, Tenant: tenant, Namespace: tenantNamespace(tenant),
			HasGRPC: true, HasHazelcast: true, ListenPort: 8443, IsStatefulSet: true,
			ZoneSpread: true, LongStartup: true,
			// Measured 2026-09-19 on the live fleet: ~10m steady per replica.
			MemRequest: "1Gi", MemLimit: "2Gi", CpuRequest: "50m", JavaHeap: "1g", JavaHeapMin: "128m"}))
	}

	// redo: Stratum's durability (decisions/stratum-per-tenant-2026-10-25.md in
	// tacplus-dev/roadmap), so it is rendered whenever Stratum is: always, as
	// the people tenant always has a Stratum. One /system instance, redo, in
	// the platform namespace, never replicated: every tenant's Stratum calls it
	// (tenant -> /system), and it keeps their logs apart by the caller's tid
	// (Jody, 2026-11-07, decisions/s2s-never-crosses-tenants-2026-10-31.md,
	// addendum: "It leaves the restore tenant"; tacplus-dev/redo#19).
	//
	// A StatefulSet for its volumeClaimTemplate: the logs live on that volume,
	// mounted at redo.Config.data_dir, and a local ack is durable once it is on
	// it. Durable across a zone loss only on a regional class, which is
	// cluster-scoped and so the cluster pipeline's: the chart only names it
	// (Config.redo_storage_class).
	//
	// Storage 10Gi is the smallest regional balanced disk; the logs are
	// compacted into each tenant's snapshot (redo.Config.compact_after), so
	// they grow with the tenants' data, not with time.
	svcs = append(svcs, withKernelServiceAuth(serviceSpec{
		Name: redoServiceName, Replicas: 1, Image: g.imageRef(cfg, redoServiceName),
		HasGRPC: true, ListenPort: 8443, IsStatefulSet: true, AdvertisesHostname: true,
		HasPVC: true, Storage: "10Gi", StorageClass: cfg.GetRedoStorageClass(), DataMountPath: RedoDataDir,
		// Measured nowhere yet: sized like the other small Go services.
		MemRequest: "128Mi", MemLimit: "512Mi", CpuRequest: "50m", GoMemLimit: "400MiB",
	}))

	// OAuth (OAuth2/OIDC broker) — always enabled.
	svcs = append(svcs, withKernelServiceAuth(serviceSpec{Name: "oauth", Replicas: topo.OauthNodes, Image: g.imageRef(cfg, "oauth"), HasGRPC: true, ListenPort: 8443, AdvertisesHostname: true,
		MemRequest: "128Mi", MemLimit: "512Mi", CpuRequest: "50m",
		// Sign in with Apple's .p8 key: oauth.Secrets.apple_signin_key_p8, which
		// tacplus's generated SecretsFromEnvVar reads from this variable.
		SecretEnvVars: []secretEnvVar{{
			EnvName:        "PROTO_SERVICES_OAUTH_SECRETS_APPLE_SIGNIN_KEY_P8",
			Key:            "apple_signin_key_p8",
			GitLabVariable: "APPLE_SIGNIN_KEY_P8",
		}}}))

	// Echo sample service — disabled by default. Stateless, no S2S deps, so it
	// needs nothing beyond the standard kernel service auth every service gets.
	if opt.GetEcho() && topo.GetEchoNodes() > 0 {
		svcs = append(svcs, withKernelServiceAuth(serviceSpec{Name: "echo", Replicas: topo.EchoNodes, Image: g.imageRef(cfg, "echo"), HasGRPC: true, ListenPort: 8443,
			MemRequest: "64Mi", MemLimit: "256Mi", CpuRequest: "25m"}))
	}

	// Messaging — the platform's message primitive. Disabled by default.
	// Stateless mediation over eventbus; its eventbus access is s2s and is
	// arranged by the generated ServiceManager, so like echo it needs nothing
	// beyond the standard kernel service auth.
	if opt.GetMessaging() && topo.GetMessagingNodes() > 0 {
		svcs = append(svcs, withKernelServiceAuth(serviceSpec{Name: "messaging", Replicas: topo.MessagingNodes, Image: g.imageRef(cfg, "messaging"), HasGRPC: true, ListenPort: 8443, AdvertisesHostname: true,
			MemRequest: "64Mi", MemLimit: "256Mi", CpuRequest: "25m"}))
	}

	// Mailbox — pull delivery over messaging's deliveries. Disabled by default,
	// same shape as messaging.
	if opt.GetMailbox() && topo.GetMailboxNodes() > 0 {
		svcs = append(svcs, withKernelServiceAuth(serviceSpec{Name: "mailbox", Replicas: topo.MailboxNodes, Image: g.imageRef(cfg, "mailbox"), HasGRPC: true, ListenPort: 8443, AdvertisesHostname: true,
			MemRequest: "64Mi", MemLimit: "256Mi", CpuRequest: "25m",
			// The crew-mail service account's JSON key:
			// mailbox.Secrets.gmail_service_account_json, which tacplus's generated
			// SecretsFromEnvVar reads from this variable.
			SecretEnvVars: []secretEnvVar{{
				EnvName:        "PROTO_SERVICES_MAILBOX_SECRETS_GMAIL_SERVICE_ACCOUNT_JSON",
				Key:            "gmail_service_account_json",
				GitLabVariable: "CREW_MAIL_SA_KEY_JSON",
			}}}))
	}

	// blobstore — the platform's binary blob primitive. Disabled by default.
	//
	// A STATEFULSET WITH A PVC PER POD, and the only service of that shape that is
	// not a Hazelcast cluster. The reasons are different from kernel's and
	// stratum's: it needs stable per-pod DNS because the pods MIRROR to each other
	// by name (blob-store-2026-09-25.md R2 — an upload is acked only when both pods
	// have the bytes), and it needs a volumeClaimTemplate because each pod holds its
	// own full copy of the files. As per-replica Deployments they would have no
	// stable name to dial and the peers could not find each other.
	//
	// ConfigHasKeyMaterial is deliberately NOT set. blobstore's config carries no
	// key material at all — its upload token is raw randomness verified by a
	// record lookup, not something signed — so a ConfigMap is the honest
	// packaging. It once carried token_hmac_key and was a Secret for that reason;
	// that key does not exist any more (decided 2026-09-27).
	//
	// Storage 20Gi is a starting point and is the one number here that is a guess:
	// it is the mirrored copy of every blob every tenant holds, so it is the field
	// to grow first. Growing it is supported — reconcileImmutableStatefulSetFields
	// expands the live PVCs and recreates the StatefulSet — and shrinking it is not.
	if opt.GetBlobstore() && topo.GetBlobstoreNodes() > 0 {
		svcs = append(svcs, withKernelServiceAuth(serviceSpec{
			Name: "blobstore", Replicas: topo.BlobstoreNodes, Image: g.imageRef(cfg, "blobstore"),
			HasGRPC: true, ListenPort: 8443,
			HasPVC: true, Storage: "20Gi", IsStatefulSet: true,
			NamedPorts: []namedPort{
				{Name: "bytes", Port: blobstoreBytesPort},
				{Name: "peer", Port: blobstorePeerPort},
			},
			ExtraEnvVars: blobstorePeersEnv(platformNS, topo.BlobstoreNodes),
			// Measured nowhere yet: this service streams bytes through a 64 KiB
			// buffer and holds no working set, so its memory is the Go runtime plus
			// one buffer per in-flight upload. Sized like the other small Go
			// services until a live cluster says otherwise.
			MemRequest: "128Mi", MemLimit: "512Mi", CpuRequest: "50m", GoMemLimit: "400MiB",
		}))
	}

	// The application's own services.
	//
	// Modeled on echo, which was the platform's only example of "a service that
	// just needs to run and authenticate to kernel": stateless, gRPC on 8443, no
	// S2S dependencies beyond the standard kernel service auth every service
	// gets. An app service that needs more than this (a PVC, extra ports, a
	// Hazelcast member) is not expressible yet and should be added deliberately
	// rather than guessed at.
	// A tenant-owned app service (registry.json's (spec.service).tenant_owned)
	// is deployed once per tenant instead of once for the cluster: object names
	// become "<svc>-<tenant>" so N tenants do not collapse into one Deployment.
	// The image is still the one service's image — the instances differ only in
	// identity, which kernel derives from the delegate, never from config here.
	// A service named in llm_credential_services has the real llm_credential
	// value injected into its bootstrap config (pkg/bootstrap/deploy.go), so
	// that config must be packaged as a Secret, not a ConfigMap — same reason
	// as kernel/gateway above. The list is config-driven, so this has to
	// be read from it rather than hardcoded per service name.
	llmCredentialServices := map[string]bool{}
	for _, name := range cfg.GetLlmCredentialServices() {
		llmCredentialServices[name] = true
	}
	for _, name := range appServiceNames(topo) {
		base := serviceSpec{
			Name: name, Replicas: topo.GetAppServices()[name], Image: g.imageRef(cfg, name),
			HasGRPC: true, ListenPort: 8443,
			ConfigHasKeyMaterial: llmCredentialServices[name],
			MemRequest:           "64Mi", MemLimit: "256Mi", CpuRequest: "25m"}
		if name == CoopServiceName {
			// The coop runs pigeons as Kubernetes Jobs in its tenants'
			// namespaces (A30: one pigeon = one Job), so it talks to the API
			// server with its own projected token.
			base.ServiceAccountTokenProjections = append(base.ServiceAccountTokenProjections, &serviceAccountTokenProjection{
				VolumeName:        "kubernetes-api-token",
				MountPath:         "/var/run/secrets/kubernetes.io/serviceaccount",
				TokenPath:         "token",
				ExpirationSeconds: 3600,
				IncludeKubeRootCA: true,
				IncludeNamespace:  true,
			})
			base.PigeonsRBAC = true
		}
		if !g.tenantOwned[name] {
			svcs = append(svcs, withKernelServiceAuth(base))
			continue
		}
		// A pinned service is one instance in one tenant, never replicated:
		// its rows are keyed by something other than the tenant, so a second
		// instance would split them. Generate has already failed if the pinned
		// tenant is not configured.
		if tenant, pinned := g.pinnedTenant[name]; pinned {
			inst := base
			inst.Name = TenantInstanceName(name, tenant)
			inst.TenantInstance = true
			inst.Tenant = tenant
			inst.Namespace = tenantNamespace(tenant)
			svcs = append(svcs, withKernelServiceAuth(inst))
			continue
		}
		for _, tenant := range cfg.GetTenants() {
			inst := base
			inst.Name = TenantInstanceName(name, tenant)
			inst.TenantInstance = true
			inst.Tenant = tenant
			inst.Namespace = tenantNamespace(tenant)
			svcs = append(svcs, withKernelServiceAuth(inst))
		}
	}

	// The letsencrypt service was rendered here, with port 80 on the gateway's
	// LoadBalancer for its HTTP-01 challenges. It retired 2026-11-04 (#21): the
	// deployment's pipeline delivers the edge certificate (tacplus-dev/roadmap
	// decisions/certificates-by-pipeline-2026-11-03.md).

	// The application proxy services (anthropic, openai, gitlab, github), the MCP
	// server and msggateway were rendered here. They were application concerns,
	// not platform, and have moved out of this repo.

	// Filter zero-replica services.
	out := svcs[:0]
	for _, s := range svcs {
		if s.Replicas > 0 {
			out = append(out, s)
		}
	}
	return out
}

// ExpectedDeploymentNames returns the set of deployment names that the
// generator would create for the given config. Used by the reconciler to
// prune stale deployments after a topology change.
func (g *Generator) ExpectedDeploymentNames(cfg *protoOperator.Config, nodeCount int) map[string]bool {
	topo := effectiveTopology(cfg, nodeCount)
	svcs := g.enabledServices(cfg, topo)
	names := make(map[string]bool)
	for _, s := range svcs {
		for i := range int(s.Replicas) {
			names[fmt.Sprintf("%s%d", s.Name, i)] = true
		}
	}
	return names
}

// BootstrapPod is one pod the chart renders that reads the chassis' bootstrap,
// a grpcconfig.Config, and the fields of it that are the pod's own.
type BootstrapPod struct {
	// Service is the service the pod runs: stratum for stratum-acme's,
	// tenantecho for tenantecho-acme's.
	Service string
	// Workload is its Deployment's or StatefulSet's name less the replica:
	// gateway, stratum-acme, tenantecho-acme, redo.
	Workload string
	// ConfigKey is the values key of its bootstrap (configValueKey).
	ConfigKey string
	// AdvertiseHost is the cluster FQDN the pod is reached at, the name its
	// SERVICE_ADVERTISE_HOST gives: a Deployment's own ClusterIP Service,
	// <workload><i>.<ns>.svc.cluster.local; a StatefulSet member under its
	// headless Service, <workload>-<i>.<workload>.<ns>.svc.cluster.local.
	AdvertiseHost string
	// InstanceID is a StatefulSet member's pod name, <workload>-<i>: the
	// identity that must be stable across restarts (its Java chassis'
	// per-instance consumer group, <label>-<instance_id>, which POD_NAME named
	// before tacplus#1061). Empty for a Deployment's pod, whose chassis picks
	// its own.
	InstanceID string
}

// BootstrapPods lists every pod the chart renders for cfg that reads a chassis
// bootstrap: every replica of every workload but kernel's (KernelBootstrap).
// The bootstrap package renders one bootstrap per entry, keyed ConfigKey, so
// the keys the chart reads and the keys the bundle supplies are one list.
//
// Each bootstrap carries its pod's advertise_host (tacplus#1061: every
// chassis advertises the host of its health endpoint as advertise_host, else
// a non-wildcard listen_address host, else its OS hostname, and reads no
// environment variable for it). Left to its hostname a Deployment's pod
// advertised its bare name (tenantecho-alpha0), which kernel refused, and a
// platform pod a name no tenant namespace resolves (seatrials, 2026-12-08).
//
// The gateway's count is topology.gateway_nodes here; a caller that renders
// the chart with a node count (effectiveTopology) sets it in cfg first
// (GatewayReplicas).
func (g *Generator) BootstrapPods(cfg *protoOperator.Config) []BootstrapPod {
	platformNS := deployment.PlatformNamespace(cfg)
	var out []BootstrapPod
	for _, svc := range g.enabledServices(cfg, effectiveTopology(cfg, 0)) {
		if svc.KernelBootstrap {
			continue
		}
		// An empty Namespace is the chart's one, values.yaml's
		// global.namespace: the platform namespace (addValuesYAML).
		ns := svc.Namespace
		if ns == "" {
			ns = platformNS
		}
		for i := range int(svc.Replicas) {
			pod := BootstrapPod{Service: svc.service(), Workload: svc.Name, ConfigKey: configValueKey(svc, i)}
			if svc.IsStatefulSet {
				pod.InstanceID = fmt.Sprintf("%s-%d", svc.Name, i)
				pod.AdvertiseHost = deployment.ServiceHost(pod.InstanceID+"."+svc.Name, ns)
			} else {
				pod.AdvertiseHost = deployment.ServiceHost(fmt.Sprintf("%s%d", svc.Name, i), ns)
			}
			out = append(out, pod)
		}
	}
	return out
}

// GatewayReplicas is how many gateway replicas Generate renders for cfg and
// nodeCount: topology.gateway_nodes, else nodeCount.
func GatewayReplicas(cfg *protoOperator.Config, nodeCount int) int32 {
	return effectiveTopology(cfg, nodeCount).GetGatewayNodes()
}

// KernelAuthServiceNames returns the sorted, de-duplicated service IDENTITIES
// this chart renders with a kernel identity for cfg's topology — the specs
// withKernelServiceAuth stamps a projected kernel token onto.
//
// A tenant's instance (stratum-<tenant>) reports its service's
// identity, not its workload name: the identity is what kernel authenticates
// and what the operator has to know about.
//
// It exists for the bootstrap package's coverage test. A new platform service
// needs a serviceSpec here AND an entry in the operator's kernel-authenticated
// map, and it is the second of those one-line additions that has been forgotten
// — twice, each time as a live crash-loop. bootstrap cannot read enabledServices
// itself and helm cannot import bootstrap (that is the cycle appServiceNames
// exists to avoid), so the comparison needs this one accessor.
func (g *Generator) KernelAuthServiceNames(cfg *protoOperator.Config, nodeCount int) []string {
	topo := effectiveTopology(cfg, nodeCount)
	seen := make(map[string]bool)
	var out []string
	for _, s := range g.enabledServices(cfg, topo) {
		if !hasKernelToken(s) {
			continue
		}
		// A tenant's instance is its service's identity, with the tenant on the
		// delegate, not in the name.
		name := s.service()
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// service is the service svc is a workload of: its name, less the tenant for
// a tenant's instance (stratum-acme is stratum).
func (svc serviceSpec) service() string {
	if svc.TenantInstance {
		return strings.TrimSuffix(svc.Name, "-"+svc.Tenant)
	}
	return svc.Name
}

func hasKernelToken(svc serviceSpec) bool {
	for _, p := range svc.ServiceAccountTokenProjections {
		if p.VolumeName == kernelTokenVolumeName {
			return true
		}
	}
	return false
}

// --- chart file generators ---

func (g *Generator) addChartYAML(charts *Charts, cfg *protoOperator.Config) error {
	tag := g.series
	content := fmt.Sprintf(`apiVersion: v2
name: schematic
description: Schematic control plane — managed by schematic-operator
type: application
version: 0.1.0
appVersion: %q
`, tag)
	charts.Files["Chart.yaml"] = []byte(content)
	return nil
}

var valuesTmpl = template.Must(template.New("values").Parse(`global:
  namespace: {{ .Namespace }}
  imagePullPolicy: {{ if .Dev }}Always{{ else }}IfNotPresent{{ end }}
  imagePullSecret: "gitlab-registry"

{{- range .Services }}
{{ .Name }}:
  image: {{ .Image }}
{{- if .HasPVC }}
  storage: {{ .Storage }}
{{- end }}
{{- if .Port }}
  port: {{ .Port }}
{{- end }}
{{- if .WebAppHostPath }}
  webappHostPath: {{ .WebAppHostPath }}
{{- end }}
{{- end }}
{{- range .PerReplicaConfigs }}
{{ . }}:
  config: ""
{{- end }}
`))

// perReplicaConfigKey holds the values.yaml key for one replica's config.
// Every workload reads per-replica keys (e.g. kernel0, gateway1) in its
// templates, so values.yaml carries each, or a template referencing
// .Values.kernel0.config fails with a nil-pointer error when no runtime
// override is provided (e.g. during a dry-run).
type perReplicaConfigKey = string

// valuesRef renders a hyphen-safe values.yaml lookup, e.g.
//
//	{{ index .Values "docmanager-acme" "config" }}
//
// A tenant-owned service's Kubernetes objects are named "<svc>-<tenant>", and
// the matching values key carries that dash. `.Values.docmanager-acme.config`
// does not parse — a Go template reads the dash as an operator, not as part of
// the key — so every per-service values lookup goes through index. Dashless
// names render identically either way.
func valuesRef(key, field string) string {
	return fmt.Sprintf("index .Values %q %q", key, field)
}

// configValueKey returns the values.yaml key holding replica i's config:
// <workload><i> (kernel0, gateway1, stratum-acme0, tenantecho-acme0), one per
// replica for every workload (KernelBootstrap, BootstrapPods). The configmap
// and the workload's checksum annotation must agree, so both go through here.
func configValueKey(svc serviceSpec, i int) string {
	return fmt.Sprintf("%s%d", svc.Name, i)
}

func (g *Generator) addValuesYAML(charts *Charts, cfg *protoOperator.Config, topo *protoOperator.Topology) error {
	svcs := g.enabledServices(cfg, topo)
	port := cfg.Port
	if port == 0 {
		port = 443
	}
	ns := deployment.PlatformNamespace(cfg)

	// Annotate the gateway serviceSpec with port and webroot so it renders
	// correctly in the range loop without creating a duplicate YAML key.
	for i, s := range svcs {
		if s.Name == "gateway" {
			svcs[i].Port = port
			svcs[i].WebAppHostPath = cfg.WebRoot
			break
		}
	}

	// Every workload uses per-replica value keys (kernel0, gateway1, …) in its
	// templates. Add placeholder entries so helm doesn't fail with a nil-pointer
	// on .Values.kernel0.config when no runtime override is present.
	var perReplica []perReplicaConfigKey
	for _, s := range svcs {
		for i := range int(s.Replicas) {
			perReplica = append(perReplica, configValueKey(s, i))
		}
	}

	var buf bytes.Buffer
	if err := valuesTmpl.Execute(&buf, map[string]any{
		"Namespace":         ns,
		"Services":          svcs,
		"Dev":               cfg.Dev || os.Getenv("SCHEMATIC_LOCAL_IMAGES") != "",
		"PerReplicaConfigs": perReplica,
	}); err != nil {
		return fmt.Errorf("rendering values.yaml: %w", err)
	}
	charts.Files["values.yaml"] = buf.Bytes()
	return nil
}

func (g *Generator) addHelpers(charts *Charts) error {
	charts.Files["templates/_helpers.tpl"] = []byte(`{{/*
Common labels applied to all resources.
*/}}
{{- define "schematic.labels" -}}
` + ManagedByLabel + `: ` + ManagedByValue + `
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end }}

{{/*
Init container that waits for kernel0:5000.
*/}}
{{- define "schematic.waitForKernel" -}}
- name: wait-for-kernel
  image: busybox:latest
  command: ["sh", "-c", "until nc -z kernel0 5000; do sleep 2; done"]
{{- end }}

{{/*
Readiness probe querying grpc.health.v1 on the plaintext health port. Liveness
uses schematic.livenessProbe instead (eventbus excepted).

These MUST target 8444, not the service port. The kubelet's gRPC probe speaks
PLAINTEXT only — it cannot do TLS — so probing 5000/8443 times out on every
request (that mistake once restarted all 12 services). tacplus serves
grpc.health.v1, and nothing else, on a separate plaintext listener on 8444.

They must also be a gRPC probe rather than tcpSocket: a TCP accept stays true
while a service's guts are dead, which is precisely how a wedged eventbus sat
1/1 Ready through drill 7. Only the health RPC reflects handler health.

timeoutSeconds is 5, NOT the k8s default of 1. A 1s budget is fine for a TCP
accept (kernel-level, cheap even mid-GC) but too tight for a health RPC that
the application must actually answer: at 1s the JVM services flapped, killed
3 times in 28 minutes by spurious liveness failures.
*/}}
{{- define "schematic.grpcProbe5000" -}}
grpc:
  port: 8444
initialDelaySeconds: 10
periodSeconds: 10
timeoutSeconds: 5
failureThreshold: 3
{{- end }}

{{- define "schematic.startupProbe5000" -}}
grpc:
  port: 8444
periodSeconds: 5
timeoutSeconds: 5
failureThreshold: 60
{{- end }}

{{- define "schematic.grpcProbe8443" -}}
grpc:
  port: 8444
initialDelaySeconds: 10
periodSeconds: 10
timeoutSeconds: 5
failureThreshold: 3
{{- end }}

{{/*
Liveness probe for every workload except eventbus. Liveness answers "is the
process alive", never "are its dependencies up". The grpc.health.v1 "" status
is dependency-gated (tacplus holds it NOT_SERVING until the required s2s
channels are up), which is readiness; using it for liveness restarted every
app pod on a kernel roll (defect #13, 10-17 19:43Z).

tcpSocket on the plaintext health listener is the process-alive signal until
tacplus serves an ungated health name (tacplus issue draft: looper
workers/tacplus-issue-liveness.md); then switch to a grpc probe with that
service name.
*/}}
{{- define "schematic.livenessProbe" -}}
tcpSocket:
  port: 8444
initialDelaySeconds: 10
periodSeconds: 10
timeoutSeconds: 5
failureThreshold: 3
{{- end }}

{{/*
Startup probe for services that depend on kernel. Gives up to 5 minutes
for kernel to come up and the service to complete init before k8s kills it.
Once the startup probe passes, the liveness probe takes over. The health
endpoint reports NOT_SERVING until bootstrap completes, so this gates on real
readiness rather than merely on the port being bound.
*/}}
{{- define "schematic.startupProbe8443" -}}
grpc:
  port: 8444
periodSeconds: 5
timeoutSeconds: 5
failureThreshold: 60
{{- end }}

{{/*
Liveness/readiness for eventbus only. eventbus embeds its Kafka broker in its
own JVM, so a restart is also a broker restart: every downstream Subscribe RPC
reconnects at once (~25 sessions within one second) and the consumer groups
rebalance. Measured partition-assignment waits in that window are 87-135s, and
eventbus answers NOT_SERVING for the duration because its health check probes
Kafka. The shared 30s budget (period 10 x threshold 3) therefore killed it
mid-rebalance on every restart, and each kill made the next rebalance dirtier —
7 restarts into CrashLoopBackOff before this was raised.

300s matches the order of magnitude startupProbe8443 already allows for a cold
start, because a post-restart rebalance is functionally a second cold start.
eventbus's own UNHEALTHY_STREAK_THRESHOLD trips first at ~240s, so the pod is
normally restarted by its own verdict and this probe is the backstop.
*/}}
{{- define "schematic.grpcProbeEventbus" -}}
grpc:
  port: 8444
initialDelaySeconds: 10
periodSeconds: 10
timeoutSeconds: 5
failureThreshold: 30
{{- end }}

{{/*
Startup probe for stratum only. Cold start now includes warm Lucene index open
plus redo-log replay, which exceeds the shared 300s budget above and got the
pod SIGTERM'd mid-replay on a live rolling restart. ~30 minutes total.
*/}}
{{- define "schematic.startupProbeStratum" -}}
grpc:
  port: 8444
periodSeconds: 10
timeoutSeconds: 5
failureThreshold: 180
{{- end }}

{{/*
imagePullSecrets block — empty when no pull secret is configured.
*/}}
{{- define "schematic.imagePullSecrets" -}}
{{- if .Values.global.imagePullSecret -}}
imagePullSecrets:
- name: {{ .Values.global.imagePullSecret }}
{{- end }}
{{- end }}
`)
	return nil
}

// addRegistrySecret emits templates/registry-secret.yaml when gitlab_registry_token is set.
// The secret provides pull credentials for registry.gitlab.com in the schematic namespace.
func (g *Generator) addRegistrySecret(charts *Charts, cfg *protoOperator.Config) error {
	token := cfg.GetGitlabRegistryToken()
	if token == "" {
		return nil
	}
	auth := base64.StdEncoding.EncodeToString([]byte("oauth2:" + token))
	dockerConfig, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"registry.gitlab.com": map[string]any{
				"username": "oauth2",
				"password": token,
				"auth":     auth,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("building dockerconfigjson: %w", err)
	}
	configB64 := base64.StdEncoding.EncodeToString(dockerConfig)
	charts.Files["templates/registry-secret.yaml"] = []byte(fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: gitlab-registry
  namespace: {{ .Values.global.namespace }}
type: kubernetes.io/dockerconfigjson
data:
  .dockerconfigjson: %s
`, configB64))
	return nil
}

func (g *Generator) addNamespace(charts *Charts, cfg *protoOperator.Config) error {
	ns := cfg.Namespace
	if ns == "" {
		ns = "schematic"
	}
	charts.Files["templates/namespace.yaml"] = []byte(fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %s
`, ns))
	return nil
}

// CoopServiceName is the platform service that runs pigeons (tacplus registry
// id 106). Listing it in app_services makes the chart grant it the tenant
// namespaces its pigeons run in; the library knows this one service by name,
// because where pigeons run is part of the coop's contract
// (A30 §3.3, §3.7), not a deployment's choice.
const CoopServiceName = "coop"

// pigeonsRBACYAML grants the coop's service account svc, in namespace ns
// where pigeons run, what the coop's Job lifecycle needs and nothing else:
// Jobs, the Secret each Job mounts, and a read of the Pods a Job runs (A30
// §3.3). No RBAC escalation is possible: the Role is namespaced and grants no
// RBAC verbs. The subject is the coop's service account in its own namespace.
func pigeonsRBACYAML(svc serviceSpec, ns string) []byte {
	return []byte(fmt.Sprintf(`apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: %[1]s-pigeons
  namespace: %[2]s
  labels:
    {{- include "schematic.labels" . | nindent 4 }}
rules:
- apiGroups: ["batch"]
  resources: ["jobs"]
  verbs: ["create", "get", "list", "watch", "delete"]
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["create", "get", "delete"]
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: %[1]s-pigeons
  namespace: %[2]s
  labels:
    {{- include "schematic.labels" . | nindent 4 }}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: %[1]s-pigeons
subjects:
- kind: ServiceAccount
  name: %[3]s
  namespace: %[4]s
`, svc.Name, ns, svc.ServiceAccountName, nsRef(svc)))
}

// pigeonsServiceName is the headless Service in each namespace pigeons run in,
// and pigeonPodLabel the label the coop puts on every pigeon pod, which the
// Service selects (tacplus-dev/coop#25, option B: the operator owns the
// Service, the coop needs no Service grant). The coop gives each pigeon's pod
// hostname pigeon-<run> and subdomain pigeonsServiceName, and writes
// <hostname>.pigeons.<ns>.svc.cluster.local into the pigeon's bootstrap as
// advertise_host (tacplus#1061): the name a pigeon advertises resolves only
// while this Service exists. publishNotReadyAddresses: the record must exist
// before the pod is Ready, at its first health report.
const (
	pigeonsServiceName = "pigeons"
	pigeonPodLabel     = "coop.tacplus.dev/pigeon"
)

// pigeonsServiceYAML is the headless Service pigeonsServiceName in ns.
func pigeonsServiceYAML(ns string) []byte {
	return []byte(fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    {{- include "schematic.labels" . | nindent 4 }}
spec:
  clusterIP: None
  publishNotReadyAddresses: true
  selector:
    %[3]s: "true"
`, pigeonsServiceName, ns, pigeonPodLabel))
}

// addPigeonsRBAC lets the coop svc run pigeons in each tenant's namespace
// (the coop's pigeons_namespace per tenant, #3): a tenant-owned coop instance
// in its own tenant's, a shared coop in every tenant's. The tenant namespace
// is deploymentproxy's, with its baseline already in place: no ingress from
// outside, egress only to the namespace itself, DNS and tac-<deployment>, and
// a quota. That is the isolation the pigeons namespace of before rendered for
// itself (A30 §3.7, no internet).
//
// Without a deployment there is no tenant namespace, and a namespace of the
// pigeons' own is cluster-scoped, which the chart may not carry: generation
// fails instead.
func (g *Generator) addPigeonsRBAC(charts *Charts, cfg *protoOperator.Config, svc serviceSpec) error {
	if cfg.GetDeployment() == "" {
		return fmt.Errorf("pigeons run in tenant namespaces, which only a deployment has: set deployment in operator.yaml")
	}
	if svc.ServiceAccountName == "" {
		return nil
	}
	owner := ""
	if svc.TenantInstance {
		owner = svc.Tenant
	}
	// The coop's config names the same set (#47): one source, so the Roles
	// and the namespaces the coop is told cannot drift apart.
	namespaces := deployment.PigeonsNamespaces(cfg, owner)
	tenants := make([]string, 0, len(namespaces))
	for tenant := range namespaces {
		tenants = append(tenants, tenant)
	}
	sort.Strings(tenants)
	var buf bytes.Buffer
	for _, tenant := range tenants {
		buf.WriteString("---\n")
		buf.Write(pigeonsRBACYAML(svc, namespaces[tenant]))
		// One Service per namespace, whichever coops run pigeons there: the
		// file is the namespace's, so two coops render it once.
		charts.Files[fmt.Sprintf("templates/pigeons/%s-service.yaml", namespaces[tenant])] = pigeonsServiceYAML(namespaces[tenant])
	}
	charts.Files[fmt.Sprintf("templates/%s/pigeons-rbac.yaml", svc.Name)] = buf.Bytes()
	return nil
}

var deploymentTmpl = template.Must(template.New("deployment").Funcs(template.FuncMap{
	"iterate": func(n int32) []int32 {
		s := make([]int32, n)
		for i := range s {
			s[i] = int32(i)
		}
		return s
	},
}).Parse(
	`{{- range $i, $_ := iterate .Replicas }}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ $.Name }}{{ $i }}
  namespace: {{ "{{" }} .Values.global.namespace {{ "}}" }}
  labels:
    {{ "{{- include \"schematic.labels\" . | nindent 4 }}" }}
spec:
  replicas: 1
  selector:
    matchLabels:
      app: {{ $.Name }}{{ $i }}
  template:
    metadata:
      labels:
        app: {{ $.Name }}{{ $i }}
        {{ "{{- include \"schematic.labels\" . | nindent 8 }}" }}
    spec:
      {{ "{{- include \"schematic.imagePullSecrets\" . | nindent 6 }}" }}
      hostname: {{ $.Name }}{{ $i }}
      {{- if $.HasPVC }}
      securityContext:
        fsGroup: 65532
      {{- end }}
      containers:
      - name: {{ $.Name }}{{ $i }}
        image: {{ "{{" }} .Values.{{ $.Name }}.image {{ "}}" }}
        imagePullPolicy: {{ "{{" }} .Values.global.imagePullPolicy {{ "}}" }}
        env:
        - name: BOOTSTRAP_CONFIG
          value: /data/bootstrap.yaml
        ports:
        - containerPort: 5000
          name: grpc
        {{- if $.HasHazelcast }}
        - containerPort: 5001
          name: hazelcast
        {{- end }}
        volumeMounts:
        - name: config
          mountPath: /data/bootstrap.yaml
          subPath: config.yaml
        {{- if $.HasPVC }}
        - name: data
          mountPath: /app/data
        {{- end }}
        startupProbe:
          {{ "{{- include \"schematic.startupProbe5000\" . | nindent 10 }}" }}
        readinessProbe:
          {{ "{{- include \"schematic.grpcProbe5000\" . | nindent 10 }}" }}
        livenessProbe:
          {{ "{{- include \"schematic.livenessProbe\" . | nindent 10 }}" }}
      volumes:
      - name: config
        configMap:
          name: {{ $.Name }}{{ $i }}-config
      {{- if $.HasPVC }}
      - name: data
        persistentVolumeClaim:
          claimName: {{ $.Name }}{{ $i }}-data
      {{- end }}
{{- end }}
`))

// bootstrapConfigPath is where a chassis generated by tacplus 2.7 or later
// reads its bootstrap config (grpcconfig's BOOTSTRAP_CONFIG_PATH): it reads
// no BOOTSTRAP_CONFIG (tacplus#262).
const bootstrapConfigPath = "/etc/tacplus/bootstrap.yaml"

// bootstrapConfigPathMount mounts a pod's bootstrap, file in volume, at
// bootstrapConfigPath too, beside the path BOOTSTRAP_CONFIG names: an image
// generated by 2.6 reads the one, by 2.8 the other, so both boot (#78) until
// the uni-config replaces BOOTSTRAP_CONFIG (#17).
func bootstrapConfigPathMount(volume, file string) string {
	return fmt.Sprintf(`        - name: %s
          mountPath: %s
          subPath: %s
`, volume, bootstrapConfigPath, file)
}

// secretEnvSecretName is the Secret holding every secret-env field of one
// service. Named for the service, not the pod: a set of pods delivered a field
// this way has to agree on it, and a per-ordinal Secret could differ.
func secretEnvSecretName(svc serviceSpec) string {
	return svc.Name + "-pipeline-secrets"
}

// secretEnvLines renders the container env entries that read that Secret.
func secretEnvLines(svc serviceSpec) string {
	var buf bytes.Buffer
	for _, e := range svc.SecretEnvVars {
		buf.WriteString(fmt.Sprintf(`        - name: %s
          valueFrom:
            secretKeyRef:
              name: %s
              key: %s
`, e.EnvName, secretEnvSecretName(svc), e.Key))
	}
	return buf.String()
}

// pipelineSecretsConfigMapName is the ConfigMap the deployment pipeline reads to
// learn which Secrets to write.
const pipelineSecretsConfigMapName = "schematic-pipeline-secrets"

// pipelineSecret is one entry of that manifest: a Secret the pipeline writes,
// the GitLab variable behind each of its keys, and the workloads to restart
// when its content changes (env from a secretKeyRef is read once, at container
// start).
type pipelineSecret struct {
	Name      string         `json:"name"`
	Workloads []string       `json:"workloads"`
	Entries   []secretEnvVar `json:"entries"`
}

// pipelineSecretsConfigMap renders the manifest of every SecretEnvVars Secret
// the chart references, so the pipeline iterates over it instead of hardcoding
// a list per secret. It is always rendered, empty when no enabled service
// declares one, so a missing ConfigMap means an older operator, not "nothing
// to write".
func pipelineSecretsConfigMap(svcs []serviceSpec) ([]byte, error) {
	secrets := []pipelineSecret{}
	for _, svc := range svcs {
		if len(svc.SecretEnvVars) == 0 {
			continue
		}
		workloads := []string{}
		if svc.IsStatefulSet {
			workloads = []string{"statefulset/" + svc.Name}
		} else {
			for i := range int(svc.Replicas) {
				workloads = append(workloads, fmt.Sprintf("deployment/%s%d", svc.Name, i))
			}
		}
		secrets = append(secrets, pipelineSecret{Name: secretEnvSecretName(svc), Workloads: workloads, Entries: svc.SecretEnvVars})
	}
	manifest, err := json.MarshalIndent(secrets, "", "  ")
	if err != nil {
		return nil, err
	}
	return []byte(fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: %s
  namespace: {{ .Values.global.namespace }}
  labels:
    {{- include "schematic.labels" . | nindent 4 }}
data:
  secrets.json: |
%s
`, pipelineSecretsConfigMapName, indentLines(string(manifest), "    "))), nil
}

// configVolumeSource renders the volume source for a service's config volume:
// a secret for key-bearing configs, a configMap otherwise.
// The runtime ConfigOverride's ConfigMap and its mount directory (see
// serviceSpec.ConfigOverrideMount). The directory is the one kernel's
// Config.config_override_path defaults into: /config-override/override.json.
const (
	kernelConfigOverrideConfigMap = "kernel-config-override"
	kernelConfigOverrideDir       = "/config-override"
)

func configVolumeSource(svc serviceSpec, name string) string {
	if svc.ConfigHasKeyMaterial {
		return fmt.Sprintf("        secret:\n          secretName: %s-config\n", name)
	}
	return fmt.Sprintf("        configMap:\n          name: %s-config\n", name)
}

// KernelMemberPort is the port kernel's Config k binds its member port on
// (tacplus-dev/kernel#42), which carries its FencedLock's Raft traffic: its
// member_listener, else kernel's own default for it. k may be nil, which means
// kernel's defaults.
func KernelMemberPort(k *protoKernel.Config) int32 {
	if port := k.GetMemberListener().GetPort(); port != 0 {
		return port
	}
	defaults := &protoKernel.Config{}
	protoKernel.ConfigDefaults(defaults)
	return defaults.GetMemberListener().GetPort()
}

// kernelRaftNetworkPolicy admits only kernel's own pods to its Hazelcast member
// port. It is the one NetworkPolicy the charts render (#24): isolation is the
// bearer token checked at every door, not the network
// (tacplus-dev/roadmap decisions/s2s-never-crosses-tenants-2026-10-31.md,
// addendum 2026-11-07 (2)), and the exception is a port with no authentication
// of its own.
//
// Kernel's Hazelcast member port (5001) is that case (#30; tacplus-dev/roadmap
// decisions/s2s-never-crosses-tenants-2026-10-31.md, addendum 2026-11-10): its
// member protocol has no authentication of its own and kernel's state lives
// there, so it admits only kernel's own pods, until kernel's member traffic
// moves behind the member port as stratum's has (tacplus-dev/kernel#47).
//
// The policy was first for kernel's Raft port (ratis_listener, 5002; the
// interim of tacplus-dev/roadmap:items/fenced-lock-consensus.md, "Decided: the
// network layer"), where Ratis's stock gRPC ran with no TLS and no
// authentication. tacplus-dev/kernel#42 moved the Raft traffic behind kernel's
// member port (member_listener, memberPort), which admits a peer by its token
// as gRPC does; nothing listens on 5002 any more, so the policy names it no
// longer. Its name stays kernel-raft, so an upgrade replaces the policy in
// place.
//
// A bare podSelector peer means this namespace, which is kernel's own: the
// platform namespace tac-<deployment> in a deployment, where every kernel of
// the deployment runs, so only the same deployment's kernel (Jody, 2026-11-07:
// cluster-to-cluster is not supported yet). Selecting kernel turns on
// default-deny for every port this policy does not name, so it names the rest
// of what kernel serves, to every source: its gRPC port and its member port,
// which check the caller's token, and the health port the kubelet probes.
func kernelRaftNetworkPolicy(svc serviceSpec, memberPort int32) []byte {
	listenPort := svc.ListenPort
	if listenPort == 0 {
		listenPort = 5000
	}
	// A rule with no ports admits every port, so the kernel-only rule is
	// rendered only with a port to name.
	kernelOnly := ""
	if svc.HasHazelcast {
		kernelOnly = fmt.Sprintf(`  # The Hazelcast member port: kernel's own pods only.
  - from:
    - podSelector:
        matchLabels:
          app: %s
    ports:
    - protocol: TCP
      port: %d
`, svc.Name, stratumHazelcastPort)
	}
	return []byte(fmt.Sprintf(`apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: %s-raft
  namespace: %s
  labels:
    {{- include "schematic.labels" . | nindent 4 }}
spec:
  podSelector:
    matchLabels:
      app: %s
  policyTypes:
  - Ingress
  ingress:
%s  # gRPC and the member port (the token is the door) and the kubelet's health
  # probe: every source.
  - ports:
    - protocol: TCP
      port: %d
    - protocol: TCP
      port: %d
    - protocol: TCP
      port: %d
`, svc.Name, nsRef(svc), svc.Name, kernelOnly, listenPort, memberPort, grpcHealthProbePort))
}

// edgeServiceYAML renders the public entry of a service with a public port
// (the gateway): ONE Service across its replicas, a ClusterIP whose endpoints
// GKE puts in a standalone NEG, the backend of the cloud's TCP proxy load
// balancer. The load balancer holds the only public address and passes TLS
// through: the gateway terminates it (tacplus-dev/roadmap
// decisions/network-exposure-2026-11-03.md, addendum "we terminate TLS, not
// the cloud"; #22). One Service rather than one per replica, so scaling the
// gateway never changes the cloud's backends.
//
// The NEG's name is a contract with tacplus-dev/cloud (README, The public
// entry): <deployment>-<service>, unique in its zone and project. Without a
// deployment the namespace stands in for it. Off GKE the annotation does
// nothing and the Service is an ordinary ClusterIP.
func edgeServiceYAML(cfg *protoOperator.Config, svc serviceSpec) []byte {
	listenPort := svc.ListenPort
	if listenPort == 0 {
		listenPort = 5000
	}
	owner := cfg.GetDeployment()
	if owner == "" {
		owner = cfg.GetNamespace()
	}
	if owner == "" {
		owner = "schematic"
	}
	return []byte(fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %s-edge
  namespace: %s
  annotations:
    cloud.google.com/neg: '{"exposed_ports": {"%d": {"name": "%s-%s"}}}'
spec:
  type: ClusterIP
  selector:
    %s: %s
  ports:
  - name: https
    port: %d
    targetPort: %d
`, svc.Name, nsRef(svc), svc.Port, owner, svc.Name, EdgePodLabel, svc.Name, svc.Port, listenPort))
}

func serviceAccountYAML(name, ns string) []byte {
	return []byte(fmt.Sprintf(`apiVersion: v1
kind: ServiceAccount
metadata:
  name: %s
  namespace: %s
  labels:
    {{- include "schematic.labels" . | nindent 4 }}
`, name, ns))
}

// nsRef is the namespace svc's objects land in, as a template renders it:
// its own namespace when it has one (a tenant instance in a deployment), else
// the chart's.
func nsRef(svc serviceSpec) string {
	if svc.Namespace != "" {
		return svc.Namespace
	}
	return "{{ .Values.global.namespace }}"
}

func (g *Generator) addService(charts *Charts, cfg *protoOperator.Config, svc serviceSpec) error {
	ns := nsRef(svc)
	if svc.AutomountServiceAccountToken == nil {
		svc.AutomountServiceAccountToken = falsePtr()
	}

	if svc.ServiceAccountName != "" {
		charts.Files[fmt.Sprintf("templates/%s/serviceaccount.yaml", svc.Name)] = serviceAccountYAML(svc.ServiceAccountName, ns)
	}
	// Kernel's TokenReview right was a ClusterRole and ClusterRoleBinding
	// rendered here. Both are cluster-scoped, which a deployment may not own:
	// the cluster pipeline binds kernel's service account to the built-in
	// system:auth-delegator instead (#3).

	// ConfigMap — or a Secret, for configs that embed private key material.
	kind, typeLine, dataField, fileStem := "ConfigMap", "", "data", "configmap"
	if svc.ConfigHasKeyMaterial {
		kind, typeLine, dataField, fileStem = "Secret", "type: Opaque\n", "stringData", "secret"
	}
	for i := range int(svc.Replicas) {
		// StatefulSet pods use hyphenated names (kernel-0); Deployments use kernel0.
		var name string
		if svc.IsStatefulSet {
			name = fmt.Sprintf("%s-%d", svc.Name, i)
		} else {
			name = fmt.Sprintf("%s%d", svc.Name, i)
		}
		configValueKey := configValueKey(svc, i)
		cmData := fmt.Sprintf(`apiVersion: v1
kind: %s
metadata:
  name: %s-config
  namespace: %s
%s%s:
  config.yaml: {{ %s | quote }}
`, kind, name, ns, typeLine, dataField, valuesRef(configValueKey, "config"))
		if svc.HasServiceConfig {
			// One service-local config per service, as the bundle keys it
			// (BundleServiceValues) and the checksum hashes it.
			cmData += fmt.Sprintf("  service.yaml: {{ %s | quote }}\n", valuesRef(svc.Name, "serviceConfig"))
		}
		charts.Files[fmt.Sprintf("templates/%s/%s-%d.yaml", svc.Name, fileStem, i)] = []byte(cmData)

		// PVC if needed — StatefulSet manages PVCs via volumeClaimTemplates.
		if svc.HasPVC && !svc.IsStatefulSet {
			charts.Files[fmt.Sprintf("templates/%s/pvc-%d.yaml", svc.Name, i)] = []byte(fmt.Sprintf(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: %s-data
  namespace: %s
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: {{ %s }}
`, name, ns, valuesRef(svc.Name, "storage")))
		}

		// Service
		listenPort := svc.ListenPort
		if listenPort == 0 {
			listenPort = 5000
		}
		hazelcastPort := ""
		if svc.HasHazelcast {
			hazelcastPort = fmt.Sprintf(`  - name: hazelcast
    port: %d
    targetPort: %d
`, stratumHazelcastPort, stratumHazelcastPort)
		}
		extraPort := ""
		if svc.ExtraPort != 0 {
			extraPort = fmt.Sprintf(`  - name: %s
    port: %d
    targetPort: %d
`, svc.ExtraPortName, svc.ExtraPort, svc.ExtraPort)
		}
		for _, np := range svc.NamedPorts {
			extraPort += fmt.Sprintf(`  - name: %s
    port: %d
    targetPort: %d
`, np.Name, np.Port, np.Port)
		}
		// Per-replica ClusterIP service for direct gRPC addressing.
		var svcSelector string
		if svc.IsStatefulSet {
			svcSelector = fmt.Sprintf("    statefulset.kubernetes.io/pod-name: %s", name)
		} else {
			svcSelector = fmt.Sprintf("    app: %s", name)
		}
		charts.Files[fmt.Sprintf("templates/%s/service-%d.yaml", svc.Name, i)] = []byte(fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %s
  namespace: %s
spec:
  selector:
%s
  ports:
  - name: grpc
    port: %d
    targetPort: %d
%s%s`, name, ns, svcSelector, listenPort, listenPort, hazelcastPort, extraPort))

	}

	if svc.Port != 0 {
		charts.Files[fmt.Sprintf("templates/%s/service-edge.yaml", svc.Name)] = edgeServiceYAML(cfg, svc)
	}

	// Headless Service for StatefulSet DNS discovery.
	if svc.IsStatefulSet {
		listenPort := svc.ListenPort
		if listenPort == 0 {
			listenPort = 5000
		}
		hazelcastHeadless := ""
		if svc.HasHazelcast {
			hazelcastHeadless = fmt.Sprintf(`  - name: hazelcast
    port: %d
    targetPort: %d
`, stratumHazelcastPort, stratumHazelcastPort)
		}
		// A StatefulSet's headless Service is what makes `<pod>.<service>:<port>`
		// resolve, so a port a PEER dials has to be here and not only on the
		// per-replica ClusterIP Service. blobstore's mirror addresses its peer
		// exactly that way.
		for _, np := range svc.NamedPorts {
			hazelcastHeadless += fmt.Sprintf(`  - name: %s
    port: %d
    targetPort: %d
`, np.Name, np.Port, np.Port)
		}
		charts.Files[fmt.Sprintf("templates/%s/service-headless.yaml", svc.Name)] = []byte(fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %s
  namespace: %s
spec:
  clusterIP: None
  # Peer DNS must resolve BEFORE a pod is Ready. Hazelcast joins at startup by
  # resolving the seed list (stratum-0.stratum, …), and a pod is not Ready until
  # after it has joined — so with the default (not-ready addresses withheld) every
  # pod in a cold start resolves nothing, decides it is alone, and forms its own
  # single-member cluster. Observed exactly that: 7x "Cannot resolve hostname
  # 'stratum-0.stratum'" per pod, three one-member clusters, each running the
  # cold-boot event-log replay independently, and a query answered by one pod
  # returning 0 records while another returned 57. They only converged later via
  # Hazelcast's split-brain merge.
  publishNotReadyAddresses: true
  selector:
    app: %s
  ports:
  - name: grpc
    port: %d
    targetPort: %d
%s`, svc.Name, ns, svc.Name, listenPort, listenPort, hazelcastHeadless))
	}

	if pdb := podDisruptionBudget(svc); pdb != nil {
		charts.Files[fmt.Sprintf("templates/%s/pdb.yaml", svc.Name)] = pdb
	}

	listenPort := svc.ListenPort
	if listenPort == 0 {
		listenPort = 5000
	}
	probeHelper := "schematic.grpcProbe5000"
	startupProbeHelper := "schematic.startupProbe5000"
	livenessProbeHelper := "schematic.livenessProbe"
	if listenPort == 8443 {
		probeHelper = "schematic.grpcProbe8443"
		startupProbeHelper = "schematic.startupProbe8443"
	}
	// stratum's cold start includes the replay of its tenant's log from redo,
	// which the shared 300s startup budget is too tight for — stratum-2 was
	// SIGTERM'd twice mid-replay on a live rolling restart. Give stratum alone a
	// longer budget (LongStartup); the shared helper still applies to every
	// other service.
	if svc.LongStartup {
		startupProbeHelper = "schematic.startupProbeStratum"
	}
	// eventbus needs a far longer liveness budget than the shared 30s: its
	// embedded broker makes every restart a rebalance storm it must be allowed
	// to finish. See schematic.grpcProbeEventbus.
	// It also keeps that gRPC helper for liveness rather than
	// schematic.livenessProbe: the 300s budget is a deliberate wedge backstop
	// and already outlasts a kernel roll.
	if svc.Name == "eventbus" {
		probeHelper = "schematic.grpcProbeEventbus"
		livenessProbeHelper = probeHelper
	}

	if svc.IsStatefulSet {
		// Generate a StatefulSet with an init container that selects the
		// per-ordinal ConfigMap based on the pod's hostname (kernel-0 → 0).
		podManagementPolicy := "Parallel"
		if svc.OrderedReady {
			podManagementPolicy = "OrderedReady"
		}
		var ssBuf bytes.Buffer
		ssBuf.WriteString(fmt.Sprintf(`---
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: %s
  namespace: %s
  labels:
    {{- include "schematic.labels" . | nindent 4 }}
spec:
  serviceName: %s
  replicas: %d
  podManagementPolicy: %s
  updateStrategy:
    type: RollingUpdate
    rollingUpdate:
      maxUnavailable: 1
  selector:
    matchLabels:
      app: %s
  template:
    metadata:
      labels:
        app: %s
%s        {{- include "schematic.labels" . | nindent 8 }}
`, svc.Name, ns, svc.Name, svc.Replicas, podManagementPolicy, svc.Name, svc.Name, servicePodLabelLine(svc)+edgePodLabelLine(svc)))
		ssBuf.WriteString(`      annotations:
`)
		for i := range int(svc.Replicas) {
			ssBuf.WriteString(fmt.Sprintf(`        checksum/config-%d: {{ %s | sha256sum | quote }}
`, i, valuesRef(configValueKey(svc, i), "config")))
		}
		ssBuf.WriteString("    spec:\n")
		ssBuf.WriteString(imagePullSecretsLines(svc))
		ssBuf.WriteString(podServiceAccountLines(svc))
		// The StatefulSet path was missing this while the Deployment path had it,
		// so the two services that own a volumeClaimTemplate -- kernel and stratum
		// -- were the two that could not write to their own volume. See
		// pvcFsGroupLines: a fresh PV is root:root 0755 and these images run as
		// `nonroot`.
		ssBuf.WriteString(pvcFsGroupLines(svc))
		ssBuf.WriteString(`      initContainers:
      - name: config-select
        image: busybox:1.36
        command: ["sh", "-c", "ORDINAL=${HOSTNAME##*-}; cp /configs/config-${ORDINAL}/config.yaml /bootstrap/bootstrap.yaml"]
` + configSelectResources + `        volumeMounts:
        - name: bootstrap
          mountPath: /bootstrap
`)
		// Mount each per-ordinal ConfigMap in the init container.
		for i := range int(svc.Replicas) {
			ssBuf.WriteString(fmt.Sprintf(`        - name: config-%d
          mountPath: /configs/config-%d
`, i, i))
		}
		bootstrapEnv := `        - name: BOOTSTRAP_CONFIG
          value: /bootstrap/bootstrap.yaml
`
		ssBuf.WriteString(schedulingLines(svc))
		ssBuf.WriteString(spreadAcrossNodesLines(svc))
		ssBuf.WriteString(zoneSpreadLines(svc))
		ssBuf.WriteString(fmt.Sprintf(`      containers:
      - name: %s
        image: {{ %s }}
        imagePullPolicy: {{ .Values.global.imagePullPolicy }}
        env:
%s        - name: NODE_NAME
          valueFrom:
            fieldRef:
              fieldPath: spec.nodeName
        - name: POD_NAME
          valueFrom:
            fieldRef:
              fieldPath: metadata.name
`, svc.Name, valuesRef(svc.Name, "image"), bootstrapEnv))
		// A member's name under the headless Service; $(POD_NAME) expands
		// because it is declared just above.
		ssBuf.WriteString(advertiseHostEnvLine(svc, deployment.ServiceHost("$(POD_NAME)."+svc.Name, ns)))
		if jo := javaOptsEnv(svc); jo != "" {
			ssBuf.WriteString(jo)
		}
		if gm := goMemLimitEnv(svc); gm != "" {
			ssBuf.WriteString(gm)
		}
		if svc.ExtraEnvVars != "" {
			ssBuf.WriteString(svc.ExtraEnvVars)
		}
		ssBuf.WriteString(secretEnvLines(svc))
		ssBuf.WriteString(fmt.Sprintf(`        ports:
        - containerPort: %d
          name: grpc
`, listenPort))
		if svc.HasHazelcast {
			ssBuf.WriteString(fmt.Sprintf(`        - containerPort: %d
          name: hazelcast
`, stratumHazelcastPort))
		}
		for _, np := range svc.NamedPorts {
			ssBuf.WriteString(fmt.Sprintf(`        - containerPort: %d
          name: %s
`, np.Port, np.Name))
		}
		ssBuf.WriteString(`        volumeMounts:
        - name: bootstrap
          mountPath: /bootstrap
` + bootstrapConfigPathMount("bootstrap", "bootstrap.yaml"))
		ssBuf.WriteString(projectedServiceAccountTokenMount(svc))
		if svc.HasPVC {
			ssBuf.WriteString(fmt.Sprintf(`        - name: data
          mountPath: %s
`, dataMountPath(svc)))
		}
		if svc.ConfigOverrideMount {
			ssBuf.WriteString(fmt.Sprintf(`        - name: config-override
          mountPath: %s
          readOnly: true
`, kernelConfigOverrideDir))
		}
		if !svc.SkipProbes {
			ssBuf.WriteString(fmt.Sprintf(`        startupProbe:
          {{- include "%s" . | nindent 10 }}
        readinessProbe:
          {{- include "%s" . | nindent 10 }}
        livenessProbe:
          {{- include "%s" . | nindent 10 }}
`, startupProbeHelper, probeHelper, livenessProbeHelper))
		}
		if rb := resourcesBlock(svc); rb != "" {
			ssBuf.WriteString(rb)
		}
		ssBuf.WriteString(`      volumes:
      - name: bootstrap
        emptyDir: {}
`)
		if svc.ConfigOverrideMount {
			ssBuf.WriteString(fmt.Sprintf(`      - name: config-override
        configMap:
          name: %s
          optional: true
`, kernelConfigOverrideConfigMap))
		}
		ssBuf.WriteString(projectedServiceAccountTokenVolume(svc))
		for i := range int(svc.Replicas) {
			name := fmt.Sprintf("%s-%d", svc.Name, i)
			ssBuf.WriteString(fmt.Sprintf(`      - name: config-%d
%s`, i, configVolumeSource(svc, name)))
		}
		if svc.HasPVC {
			ssBuf.WriteString(fmt.Sprintf(`  volumeClaimTemplates:
  - metadata:
      name: data
    spec:
      accessModes: [ReadWriteOnce]
%s      resources:
        requests:
          storage: {{ %s }}
`, storageClassLine(svc), valuesRef(svc.Name, "storage")))
		}
		charts.Files[fmt.Sprintf("templates/%s/statefulset.yaml", svc.Name)] = ssBuf.Bytes()
	} else {
		// Generate individual Deployments — one per replica, named <service><index>.
		var deployBuf bytes.Buffer
		for i := range int(svc.Replicas) {
			name := fmt.Sprintf("%s%d", svc.Name, i)
			// A Deployment that owns a ReadWriteOnce PVC must NOT surge a second
			// pod: the default RollingUpdate starts the new pod before the old one
			// terminates, both mount the same volume on this single node, and the
			// old pod still holds the data-dir lock. The new pod then fails to
			// start, never becomes Ready, so the old pod is never torn down — a
			// deadlock. Observed on eventbus: the new pod CrashLooped on Kafka's
			// data-dir lock while the old pod kept serving.
			strategy := ""
			if svc.HasPVC {
				strategy = "  strategy:\n    type: Recreate\n"
			}
			deployBuf.WriteString(fmt.Sprintf(`---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
  namespace: %s
  labels:
    {{- include "schematic.labels" . | nindent 4 }}
spec:
  replicas: 1
%s  selector:
    matchLabels:
      app: %s
  template:
    metadata:
      labels:
        app: %s
%s        {{- include "schematic.labels" . | nindent 8 }}
      annotations:
        checksum/config: {{ %s | sha256sum | quote }}
`, name, ns, strategy, name, name, servicePodLabelLine(svc)+edgePodLabelLine(svc), valuesRef(configValueKey(svc, i), "config")))
			if svc.HasServiceConfig {
				deployBuf.WriteString(fmt.Sprintf(`        checksum/service-config: {{ %s | sha256sum | quote }}
`, valuesRef(svc.Name, "serviceConfig")))
			}
			deployBuf.WriteString(fmt.Sprintf(`    spec:
%s%s
      hostname: %s
%s%s      containers:
      - name: %s
        image: {{ %s }}
        imagePullPolicy: {{ .Values.global.imagePullPolicy }}
        env:
        - name: BOOTSTRAP_CONFIG
          value: /data/bootstrap.yaml
        - name: NODE_NAME
          valueFrom:
            fieldRef:
              fieldPath: spec.nodeName
        - name: POD_NAME
          valueFrom:
            fieldRef:
              fieldPath: metadata.name
`, imagePullSecretsLines(svc), podServiceAccountLines(svc), name, schedulingLines(svc)+spreadAcrossNodesLines(svc), pvcFsGroupLines(svc), name, valuesRef(svc.Name, "image")))
			// The replica's own ClusterIP Service (addService), which reaches
			// this pod alone.
			deployBuf.WriteString(advertiseHostEnvLine(svc, deployment.ServiceHost(name, ns)))
			if jo := javaOptsEnv(svc); jo != "" {
				deployBuf.WriteString(jo)
			}
			if gm := goMemLimitEnv(svc); gm != "" {
				deployBuf.WriteString(gm)
			}
			if svc.WebAppHostPath != "" {
				// Dev-mode webapp hot reload: gateway reads WEB_ROOT and serves
				// SPA files from disk instead of the embedded bundle. The host
				// directory is bind-mounted via hostPath below.
				deployBuf.WriteString("        - name: WEB_ROOT\n          value: /web/app\n")
			}
			if svc.ExtraEnvVars != "" {
				deployBuf.WriteString(svc.ExtraEnvVars)
			}
			deployBuf.WriteString(secretEnvLines(svc))
			if len(svc.NodeModes) > 0 {
				nodeMode := "alpha"
				if i < len(svc.NodeModes) {
					nodeMode = svc.NodeModes[i]
				}
				deployBuf.WriteString(fmt.Sprintf(`        - name: NODE_MODE
          value: %s
`, nodeMode))
			}
			deployBuf.WriteString(fmt.Sprintf(`        ports:
        - containerPort: %d
          name: grpc
`, listenPort))
			if svc.HasHazelcast {
				deployBuf.WriteString(`        - containerPort: 5001
          name: hazelcast
`)
			}
			deployBuf.WriteString(`        volumeMounts:
        - name: config
          mountPath: /data/bootstrap.yaml
          subPath: config.yaml
` + bootstrapConfigPathMount("config", "config.yaml"))
			if svc.HasServiceConfig {
				deployBuf.WriteString(`        - name: config
          mountPath: /data/service.yaml
          subPath: service.yaml
`)
			}
			if svc.HasPVC {
				deployBuf.WriteString(`        - name: data
          mountPath: /app/data
`)
			}
			deployBuf.WriteString(projectedServiceAccountTokenMount(svc))
			if svc.WebAppHostPath != "" {
				deployBuf.WriteString(`        - name: webapp
          mountPath: /web/app
          readOnly: true
`)
			}
			if !svc.SkipProbes {
				deployBuf.WriteString(fmt.Sprintf(`        startupProbe:
          {{- include "%s" . | nindent 10 }}
        readinessProbe:
          {{- include "%s" . | nindent 10 }}
        livenessProbe:
          {{- include "%s" . | nindent 10 }}
`, startupProbeHelper, probeHelper, livenessProbeHelper))
			}
			if rb := resourcesBlock(svc); rb != "" {
				deployBuf.WriteString(rb)
			}
			deployBuf.WriteString(`      volumes:
      - name: config
`)
			deployBuf.WriteString(configVolumeSource(svc, name))
			if svc.HasPVC {
				deployBuf.WriteString(fmt.Sprintf(`      - name: data
        persistentVolumeClaim:
          claimName: %s-data
`, name))
			}
			deployBuf.WriteString(projectedServiceAccountTokenVolume(svc))
			if svc.WebAppHostPath != "" {
				deployBuf.WriteString(fmt.Sprintf(`      - name: webapp
        hostPath:
          path: %s
          type: Directory
`, svc.WebAppHostPath))
			}
		}
		charts.Files[fmt.Sprintf("templates/%s/deployment.yaml", svc.Name)] = deployBuf.Bytes()
	}

	return nil
}

// dataMountPath is where svc's PVC is mounted in its container.
func dataMountPath(svc serviceSpec) string {
	if svc.DataMountPath != "" {
		return svc.DataMountPath
	}
	return "/app/data"
}

// storageClassLine is a volumeClaimTemplate's storageClassName, or nothing
// when svc names no class.
func storageClassLine(svc serviceSpec) string {
	if svc.StorageClass == "" {
		return ""
	}
	return fmt.Sprintf("      storageClassName: %q\n", svc.StorageClass)
}

func indentLines(s, prefix string) string {
	lines := strings.SplitAfter(s, "\n")
	for i, l := range lines {
		if l != "" && l != "\n" {
			lines[i] = prefix + l
		}
	}
	return strings.Join(lines, "")
}
