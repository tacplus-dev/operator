package helm

import (
	"fmt"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	k8syaml "sigs.k8s.io/yaml"

	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// A gateway count left at 0 defaults to the cluster's node count, which is
// clamped to the proto's int32 rather than wrapping (#28).
func TestEffectiveTopologyClampsGatewayNodesToInt32(t *testing.T) {
	if bits.UintSize < 64 {
		t.Skip("int is 32 bits: a node count cannot exceed math.MaxInt32")
	}
	nodeCount := math.MaxInt32
	nodeCount++
	if got := effectiveTopology(&protoOperator.Config{}, nodeCount).GetGatewayNodes(); got != math.MaxInt32 {
		t.Fatalf("GatewayNodes = %d, want %d", got, int32(math.MaxInt32))
	}
	if got := effectiveTopology(&protoOperator.Config{}, 3).GetGatewayNodes(); got != 3 {
		t.Fatalf("GatewayNodes = %d, want 3", got)
	}
}

func TestGenerateKernelProjectedTokens(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes: 1,
		},
	})

	statefulSet := chartFile(t, charts, "templates/kernel/statefulset.yaml")
	if strings.Contains(statefulSet, "KERNEL_K8S_TOKEN_AUDIENCE") {
		t.Fatal("kernel audience must come from the typed config")
	}
	for _, want := range []string{
		"serviceAccountName: kernel",
		"automountServiceAccountToken: false",
		"defaultMode: 0444",
		"path: token",
		"- name: kubernetes-api-token\n          mountPath: /var/run/secrets/kubernetes.io/serviceaccount\n          readOnly: true",
		"- name: kubernetes-api-token\n        projected:",
		"defaultMode: 0444",
		"expirationSeconds: 3600",
		"name: kube-root-ca.crt",
		"path: ca.crt",
		"- downwardAPI:",
		"path: namespace",
		"fieldPath: metadata.namespace",
	} {
		if !strings.Contains(statefulSet, want) {
			t.Fatalf("kernel StatefulSet missing %q\n--- statefulset ---\n%s", want, statefulSet)
		}
	}

	// Kernel's TokenReview right is the cluster pipeline's system:auth-delegator
	// binding; the chart renders no ClusterRole for it (#3).
	if _, ok := charts.Files["templates/kernel/tokenreview-rbac.yaml"]; ok {
		t.Fatal("kernel still renders a cluster-scoped TokenReview ClusterRole")
	}
}

func TestGeneratedServiceWorkloadsUseProjectedKernelToken(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			EventbusNodes: 1,
			GatewayNodes:  1,
			OauthNodes:    1,
			EchoNodes:     1,
			OpaNodes:      1,
		},
		OptionalServices: &protoOperator.OptionalServices{
			Oauth: true,
			Echo:  true,
		},
	})

	services := []string{
		"eventbus",
		"gateway",
		"opa",
		"stratum-people",
		"oauth",
		"echo",
	}
	for _, service := range services {
		t.Run(service, func(t *testing.T) {
			// A tenant's stratum is a StatefulSet (its Hazelcast members need
			// stable per-pod DNS), so its workload file is named differently.
			// The projected-token assertions below apply to either shape.
			path := "templates/" + service + "/deployment.yaml"
			if _, ok := charts.Files[path]; !ok {
				path = "templates/" + service + "/statefulset.yaml"
			}
			deployment := chartFile(t, charts, path)
			for _, want := range []string{
				"serviceAccountName: " + service,
				"automountServiceAccountToken: false",
				"- name: kernel-token\n          mountPath: /var/run/secrets/schematic/kernel\n          readOnly: true",
				"- name: kernel-token\n        projected:",
				"defaultMode: 0444",
				"path: token",
				"audience: schematic-kernel",
				"expirationSeconds: 3600",
			} {
				if !strings.Contains(deployment, want) {
					t.Fatalf("%s Deployment missing %q\n--- deployment ---\n%s", service, want, deployment)
				}
			}
			// The chassis finds the token through its bootstrap's
			// k8s_token_file (pkg/bootstrap's
			// TestEveryServiceBootstrapNamesItsKernelTokenFile), not an
			// environment variable (tacplus#262, #17).
			if strings.Contains(deployment, "KERNEL_K8S_TOKEN_FILE") {
				t.Errorf("%s workload still sets KERNEL_K8S_TOKEN_FILE, which no image reads\n--- deployment ---\n%s", service, deployment)
			}
		})
	}
	for _, service := range services {
		rbac := chartFile(t, charts, "templates/"+service+"/serviceaccount.yaml")
		if !strings.Contains(rbac, "name: "+service) {
			t.Fatalf("%s ServiceAccount missing service name\n--- serviceaccount ---\n%s", service, rbac)
		}
	}
}

func TestOperatorDeploymentUsesExplicitKubernetesAPITokenProjection(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "helm", "templates", "deployment.yaml"))
	if err != nil {
		t.Fatalf("read operator Deployment template: %v", err)
	}
	deployment := string(data)
	for _, want := range []string{
		"serviceAccountName: schematic-operator",
		"automountServiceAccountToken: false",
		"- name: kubernetes-api-token\n          mountPath: /var/run/secrets/kubernetes.io/serviceaccount\n          readOnly: true",
		"- name: kubernetes-api-token\n        projected:",
		"defaultMode: 0444",
		"path: token",
		"expirationSeconds: 3600",
		"name: kube-root-ca.crt",
		"path: ca.crt",
		"- downwardAPI:",
		"path: namespace",
		"fieldPath: metadata.namespace",
	} {
		if !strings.Contains(deployment, want) {
			t.Fatalf("operator Deployment missing %q\n--- deployment ---\n%s", want, deployment)
		}
	}
}

// stripYAMLComments drops comment lines so a "must NOT grant" assertion cannot
// be satisfied by a resource name that only appears in prose.
func stripYAMLComments(s string) string {
	var kept []string
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func TestOperatorChartRBACCanManageGeneratedServiceRBAC(t *testing.T) {
	readTemplate := func(name string) string {
		data, err := os.ReadFile(filepath.Join("..", "..", "helm", "templates", name))
		if err != nil {
			t.Fatalf("read operator %s template: %v", name, err)
		}
		return stripYAMLComments(string(data))
	}
	clusterRole := readTemplate("clusterrole.yaml")
	role := readTemplate("role.yaml")

	// Cluster-scoped objects the operator genuinely has to reach: the
	// <service>-tokenreview ClusterRole/ClusterRoleBinding pair the generated
	// service chart emits, plus the TokenReview permission RBAC escalation
	// prevention requires it to hold before it can mint that ClusterRole.
	for _, want := range []string{
		"- clusterroles",
		"- clusterrolebindings",
		"- tokenreviews",
		`resources: ["nodes"]`,
		`resources: ["namespaces"]`,
	} {
		if !strings.Contains(clusterRole, want) {
			t.Fatalf("operator ClusterRole missing %q\n--- clusterrole ---\n%s", want, clusterRole)
		}
	}

	// Everything else is namespaced, including the <service>-pigeons Role the
	// generated chart emits and the pods/get the operator must hold to mint it.
	for _, want := range []string{
		"- roles",
		"- rolebindings",
		"- pods",
		"- deployments",
		"- statefulsets",
		"- services",
		"- serviceaccounts",
		"- configmaps",
		`resources: ["secrets"]`,
		"- persistentvolumeclaims",
		`resources: ["leases"]`,
		`resources: ["events"]`,
		// The harness CronJobs (D27), and the pods/delete the operator must hold
		// to mint the harness-chaos Role that grants it. The reconciler lists
		// pods through its cache and deletes those stuck on an old StatefulSet
		// revision (defect #15), so it also needs list and watch.
		"- cronjobs",
		`verbs: ["get", "list", "watch", "delete"]`,
	} {
		if !strings.Contains(role, want) {
			t.Fatalf("operator Role missing %q\n--- role ---\n%s", want, role)
		}
	}

	// The point of the split: none of the namespaced grants may leak back into
	// the ClusterRole, where they would apply to every namespace in the cluster.
	for _, forbidden := range []string{
		"- roles",
		"- rolebindings",
		"- pods",
		"- deployments",
		"- statefulsets",
		"- services",
		"- serviceaccounts",
		"- configmaps",
		"- secrets",
		`resources: ["secrets"]`,
		"- persistentvolumeclaims",
		`resources: ["leases"]`,
		`resources: ["events"]`,
	} {
		if strings.Contains(clusterRole, forbidden) {
			t.Fatalf("operator ClusterRole grants %q cluster-wide; it belongs in the namespaced Role\n--- clusterrole ---\n%s", forbidden, clusterRole)
		}
	}

	// The Role must be bound in every managed namespace, with the subject
	// pinned to the namespace the operator ServiceAccount actually lives in.
	for _, want := range []string{
		".Values.operator.managedNamespaces",
		"kind: RoleBinding",
		"namespace: {{ $ns }}",
		"namespace: {{ $.Values.operator.namespace }}",
	} {
		if !strings.Contains(role, want) {
			t.Fatalf("operator Role template missing %q\n--- role ---\n%s", want, role)
		}
	}
}

// TestSingleNodeKernelValuesAndTemplates verifies that a 1-node kernel topology
// produces a values.yaml with a kernel0 placeholder and templates that reference
// .Values.kernel0.config — the combination that previously caused a nil-pointer
// error during helm install dry-run.
func TestSingleNodeKernelValuesAndTemplates(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes: 1,
		},
	})

	// values.yaml must contain the per-replica key kernel0 (and no kernel1).
	values := chartFile(t, charts, "values.yaml")
	if !strings.Contains(values, "kernel0:") {
		t.Fatalf("values.yaml missing kernel0 placeholder\n--- values.yaml ---\n%s", values)
	}
	if strings.Contains(values, "kernel1:") {
		t.Fatalf("values.yaml unexpectedly contains kernel1 for a 1-node topology\n--- values.yaml ---\n%s", values)
	}

	// secret-0.yaml (kernel's config holds key material) must reference the
	// kernel0 config value, not kernel's. Values lookups render as
	// `index .Values "<key>" "config"` so that hyphenated per-tenant keys parse.
	cm := chartFile(t, charts, "templates/kernel/secret-0.yaml")
	if !strings.Contains(cm, `index .Values "kernel0" "config"`) {
		t.Fatalf("kernel secret-0 must reference the kernel0 config value\n--- secret ---\n%s", cm)
	}

	// statefulset.yaml must checksum the kernel0 config value in its annotations.
	ss := chartFile(t, charts, "templates/kernel/statefulset.yaml")
	if !strings.Contains(ss, `index .Values "kernel0" "config"`) {
		t.Fatalf("kernel statefulset must reference the kernel0 config value\n--- statefulset ---\n%s", ss)
	}
}

// TestEventbusReadsOneConfigPerReplica pins that each eventbus Deployment
// reads a config of its own, eventbus<i>: its Java chassis advertises its
// bootstrap's listen_address.host, and its hostname (the bare eventbus0) when
// that is 0.0.0.0, which no tenant namespace resolves (#61, seatrials deploy
// AB: every tenantecho dialled eventbus0:8443). The Deployment's checksum
// hashes the same key, or a changed host would not roll the pod.
func TestEventbusReadsOneConfigPerReplica(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes:   1,
			EventbusNodes: 2,
		},
	})

	deploy := chartFile(t, charts, "templates/eventbus/deployment.yaml")
	values := chartFile(t, charts, "values.yaml")
	for i := range 2 {
		cm := chartFile(t, charts, fmt.Sprintf("templates/eventbus/configmap-%d.yaml", i))
		if !strings.Contains(cm, fmt.Sprintf(`index .Values "eventbus%d" "config"`, i)) {
			t.Errorf("eventbus configmap-%d must reference the eventbus%d config value\n--- configmap ---\n%s", i, i, cm)
		}
		if !strings.Contains(deploy, fmt.Sprintf(`checksum/config: {{ index .Values "eventbus%d" "config" | sha256sum | quote }}`, i)) {
			t.Errorf("eventbus%d's checksum/config must hash eventbus%d's config\n--- deployment ---\n%s", i, i, deploy)
		}
		if !strings.Contains(values, fmt.Sprintf("\neventbus%d:\n  config: \"\"\n", i)) {
			t.Errorf("values.yaml has no eventbus%d config placeholder\n--- values.yaml ---\n%s", i, values)
		}
	}
	if strings.Contains(deploy, `index .Values "eventbus" "config"`) {
		t.Errorf("an eventbus Deployment still hashes the shared eventbus config\n--- deployment ---\n%s", deploy)
	}
}

// TestEveryWorkloadReadsOneConfigPerReplica pins eventbus's per-replica
// config for every Deployment and StatefulSet: each pod's bootstrap names the
// host it advertises (tacplus#1061; BootstrapPods), so gateway1 reads
// gateway1's and blobstore-1 blobstore1's, never a config shared under the
// service name. The checksum hashes the same key, or a changed host would not
// roll the pod.
func TestEveryWorkloadReadsOneConfigPerReplica(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace:        "schematic",
		OptionalServices: &protoOperator.OptionalServices{Blobstore: true},
		Topology: &protoOperator.Topology{
			KernelNodes:    1,
			GatewayNodes:   2,
			OpaNodes:       2,
			BlobstoreNodes: 2,
		},
	})
	values := chartFile(t, charts, "values.yaml")
	for _, svc := range []string{"gateway", "opa"} {
		deploy := chartFile(t, charts, fmt.Sprintf("templates/%s/deployment.yaml", svc))
		if strings.Contains(deploy, fmt.Sprintf(`index .Values %q "config"`, svc)) {
			t.Errorf("a %s Deployment still hashes the shared %s config\n--- deployment ---\n%s", svc, svc, deploy)
		}
	}
	for _, key := range []string{"gateway0", "gateway1", "opa0", "opa1"} {
		svc := strings.TrimRight(key, "0123456789")
		i := key[len(svc):]
		// The gateway's config carries its edge key: a Secret.
		file := fmt.Sprintf("templates/%s/configmap-%s.yaml", svc, i)
		if svc == "gateway" {
			file = fmt.Sprintf("templates/%s/secret-%s.yaml", svc, i)
		}
		cm := chartFile(t, charts, file)
		if !strings.Contains(cm, fmt.Sprintf(`index .Values %q "config"`, key)) {
			t.Errorf("%s's config must reference the %s config value\n--- config ---\n%s", key, key, cm)
		}
		deploy := chartFile(t, charts, fmt.Sprintf("templates/%s/deployment.yaml", svc))
		if !strings.Contains(deploy, fmt.Sprintf(`checksum/config: {{ index .Values %q "config" | sha256sum | quote }}`, key)) {
			t.Errorf("%s's checksum/config must hash %s's config\n--- deployment ---\n%s", key, key, deploy)
		}
		if !strings.Contains(values, fmt.Sprintf("\n%s:\n  config: \"\"\n", key)) {
			t.Errorf("values.yaml has no %s config placeholder\n--- values.yaml ---\n%s", key, values)
		}
	}
	ss := chartFile(t, charts, "templates/blobstore/statefulset.yaml")
	for i := range 2 {
		cm := chartFile(t, charts, fmt.Sprintf("templates/blobstore/configmap-%d.yaml", i))
		if !strings.Contains(cm, fmt.Sprintf(`index .Values "blobstore%d" "config"`, i)) {
			t.Errorf("blobstore configmap-%d must reference the blobstore%d config value\n--- configmap ---\n%s", i, i, cm)
		}
		if !strings.Contains(ss, fmt.Sprintf(`checksum/config-%d: {{ index .Values "blobstore%d" "config" | sha256sum | quote }}`, i, i)) {
			t.Errorf("blobstore statefulset checksum/config-%d must hash blobstore%d's config\n--- statefulset ---\n%s", i, i, ss)
		}
	}
	var vals map[string]map[string]any
	if err := k8syaml.Unmarshal([]byte(values), &vals); err != nil {
		t.Fatal(err)
	}
	for _, svc := range []string{"kernel", "gateway", "opa", "blobstore"} {
		if _, ok := vals[svc]["config"]; ok {
			t.Errorf("values.yaml carries a %s config shared under the service name\n--- values.yaml ---\n%s", svc, values)
		}
	}
}

// TestBootstrapPodsAreTheChartsPods pins BootstrapPods to the chart: one
// entry per replica of every workload but kernel's, each keyed as its
// ConfigMap reads it, advertising its own Service (a Deployment's) or its
// name under the headless Service (a StatefulSet member's, which also has its
// pod name as instance_id), in the namespace it runs in.
func TestBootstrapPodsAreTheChartsPods(t *testing.T) {
	cfg := deploymentConfig("prod")
	g := New("test", "1.2", nil, map[string]bool{"docmanager": true}, nil)
	got := map[string]BootstrapPod{}
	for _, p := range g.BootstrapPods(cfg) {
		if _, dup := got[p.ConfigKey]; dup {
			t.Errorf("two pods read %s", p.ConfigKey)
		}
		got[p.ConfigKey] = p
	}
	want := map[string]BootstrapPod{
		"gateway1":         {Service: "gateway", Workload: "gateway", ConfigKey: "gateway1", AdvertiseHost: "gateway1.tac-prod.svc.cluster.local"},
		"docmanager-beta0": {Service: "docmanager", Workload: "docmanager-beta", ConfigKey: "docmanager-beta0", AdvertiseHost: "docmanager-beta0.tac-prod-b1c2d3e4.svc.cluster.local"},
		"redo0":            {Service: "redo", Workload: "redo", ConfigKey: "redo0", AdvertiseHost: "redo-0.redo.tac-prod.svc.cluster.local", InstanceID: "redo-0"},
		"blobstore1":       {Service: "blobstore", Workload: "blobstore", ConfigKey: "blobstore1", AdvertiseHost: "blobstore-1.blobstore.tac-prod.svc.cluster.local", InstanceID: "blobstore-1"},
		"stratum-acme0":    {Service: "stratum", Workload: "stratum-acme", ConfigKey: "stratum-acme0", AdvertiseHost: "stratum-acme-0.stratum-acme.tac-prod-a1b2c3d4.svc.cluster.local", InstanceID: "stratum-acme-0"},
		"stratum-people0":  {Service: "stratum", Workload: "stratum-people", ConfigKey: "stratum-people0", AdvertiseHost: "stratum-people-0.stratum-people.tac-prod-00000001.svc.cluster.local", InstanceID: "stratum-people-0"},
		"widgeter0":        {Service: "widgeter", Workload: "widgeter", ConfigKey: "widgeter0", AdvertiseHost: "widgeter0.tac-prod.svc.cluster.local"},
		"eventbus0":        {Service: "eventbus", Workload: "eventbus", ConfigKey: "eventbus0", AdvertiseHost: "eventbus0.tac-prod.svc.cluster.local"},
		"docmanager-acme0": {Service: "docmanager", Workload: "docmanager-acme", ConfigKey: "docmanager-acme0", AdvertiseHost: "docmanager-acme0.tac-prod-a1b2c3d4.svc.cluster.local"},
		"oauth0":           {Service: "oauth", Workload: "oauth", ConfigKey: "oauth0", AdvertiseHost: "oauth0.tac-prod.svc.cluster.local"},
	}
	for key, w := range want {
		if got[key] != w {
			t.Errorf("BootstrapPods[%s] = %+v, want %+v", key, got[key], w)
		}
	}
	for key := range got {
		if strings.HasPrefix(key, "kernel") {
			t.Errorf("BootstrapPods lists kernel's %s: its bootstrap is a kernel.Config", key)
		}
	}
	// One per pod the chart renders but kernel's: every per-replica
	// ConfigMap or Secret the chart renders is read by exactly one.
	charts := generateDeployment(t, cfg)
	var cms int
	for name, data := range charts.Files {
		if !strings.Contains(name, "/configmap-") && !strings.Contains(name, "/secret-") || strings.HasPrefix(name, "templates/kernel/") {
			continue
		}
		cms++
		var found bool
		for key := range got {
			if strings.Contains(string(data), fmt.Sprintf(`index .Values %q "config"`, key)) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s reads a config BootstrapPods does not list\n%s", name, data)
		}
	}
	if cms != len(got) {
		t.Errorf("the chart renders %d pod configs, BootstrapPods lists %d", cms, len(got))
	}
}

// TestTenantStratumReadsOneConfigPerMember pins that a tenant's Stratum, a
// multi-replica StatefulSet, reads one config per member, stratum-<tenant><i>,
// as kernel does: each member's bootstrap names the host it advertises (#61:
// left to its hostname, the Java chassis advertised the bare stratum-alpha-0,
// and kernel refused it). The bundle supplies exactly those keys; a key nothing
// populates starts the pod with an empty config ("data is null or empty").
func TestTenantStratumReadsOneConfigPerMember(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Tenants:   []string{"acme"},
		Topology: &protoOperator.Topology{
			KernelNodes:    1,
			StratumMembers: 3,
		},
	})

	ss := chartFile(t, charts, "templates/stratum-acme/statefulset.yaml")
	if !strings.Contains(ss, "replicas: 3") {
		t.Fatalf("guard: expected a 3-replica stratum-acme StatefulSet\n--- statefulset ---\n%s", ss)
	}

	for i := range 3 {
		cm := chartFile(t, charts, fmt.Sprintf("templates/stratum-acme/configmap-%d.yaml", i))
		if !strings.Contains(cm, fmt.Sprintf(`index .Values "stratum-acme%d" "config"`, i)) {
			t.Errorf("stratum-acme configmap-%d must reference the stratum-acme%d config value\n--- configmap ---\n%s", i, i, cm)
		}
		// The StatefulSet's checksum annotation must name the same key.
		if !strings.Contains(ss, fmt.Sprintf(`checksum/config-%d: {{ index .Values "stratum-acme%d" "config" | sha256sum | quote }}`, i, i)) {
			t.Errorf("stratum-acme statefulset checksum/config-%d must hash stratum-acme%d's config\n--- statefulset ---\n%s", i, i, ss)
		}
	}

	// The headless Service must publish not-ready addresses, or the members
	// cannot resolve each other at startup and split into one-member clusters.
	hs := chartFile(t, charts, "templates/stratum-acme/service-headless.yaml")
	if !strings.Contains(hs, "publishNotReadyAddresses: true") {
		t.Errorf("headless Service must set publishNotReadyAddresses\n--- service ---\n%s", hs)
	}

	// values.yaml carries a placeholder for each member's config.
	values := chartFile(t, charts, "values.yaml")
	for i := range 3 {
		if !strings.Contains(values, fmt.Sprintf("\nstratum-acme%d:\n  config: \"\"\n", i)) {
			t.Errorf("values.yaml has no stratum-acme%d config placeholder\n--- values.yaml ---\n%s", i, values)
		}
	}
}

// stratumDeploymentConfig is deployment prod with tenants acme and beta, and
// restore listed too.
func stratumDeploymentConfig() *protoOperator.Config {
	return &protoOperator.Config{
		Deployment: "prod",
		Tenants:    []string{"acme", "beta", "restore"},
		TenantIds:  map[string]string{"acme": "a1b2c3d4", "beta": "b1c2d3e4"},
		Topology:   &protoOperator.Topology{KernelNodes: 1, GatewayNodes: 1},
	}
}

// Stratum is per tenant (#2): one StatefulSet, stratum-<tenant>, for every
// listed tenant but restore and for people, in the tenant's own namespace,
// running as its own service account there. Nothing of the shared cluster is
// left: no stratum in the platform namespace, no search members, no volume, no
// env seeds or roles, no working-set port. A member's seeds are state kernel
// delivers (StratumSeedMembers), and its member port is 5001 only.
func TestEachTenantGetsItsOwnStratum(t *testing.T) {
	charts := generateTestChart(t, stratumDeploymentConfig())

	for tenant, ns := range map[string]string{
		"acme":   "tac-prod-a1b2c3d4",
		"beta":   "tac-prod-b1c2d3e4",
		"people": "tac-prod-00000001",
	} {
		name := "stratum-" + tenant
		ss := chartFile(t, charts, "templates/"+name+"/statefulset.yaml")
		for _, want := range []string{
			"kind: StatefulSet\nmetadata:\n  name: " + name + "\n  namespace: " + ns + "\n",
			"serviceName: " + name + "\n",
			"replicas: 1\n",
			"serviceAccountName: " + name + "\n",
			"containerPort: 5001",
			`image: {{ index .Values "` + name + `" "image" }}`,
			"schematic.startupProbeStratum",
		} {
			if !strings.Contains(ss, want) {
				t.Errorf("%s statefulset missing %q\n--- statefulset ---\n%s", name, want, ss)
			}
		}
		for _, unwanted := range []string{"volumeClaimTemplates", "name: data", "STRATUM_", "5701", "hazelcast-ws"} {
			if strings.Contains(ss, unwanted) {
				t.Errorf("%s statefulset carries %q\n--- statefulset ---\n%s", name, unwanted, ss)
			}
		}
		if sa := chartFile(t, charts, "templates/"+name+"/serviceaccount.yaml"); !strings.Contains(sa, "name: "+name+"\n  namespace: "+ns+"\n") {
			t.Errorf("%s service account not in %s\n--- serviceaccount ---\n%s", name, ns, sa)
		}
		hs := chartFile(t, charts, "templates/"+name+"/service-headless.yaml")
		if !strings.Contains(hs, "name: "+name+"\n  namespace: "+ns+"\n") || !strings.Contains(hs, "port: 5001") {
			t.Errorf("%s headless Service must be in %s and publish the member port\n--- service ---\n%s", name, ns, hs)
		}
	}

	for path := range charts.Files {
		for _, gone := range []string{"templates/stratum/", "templates/stratum-search/", "templates/stratum-restore/"} {
			if strings.HasPrefix(path, gone) {
				t.Errorf("rendered %s", path)
			}
		}
	}
	values := chartFile(t, charts, "values.yaml")
	for _, gone := range []string{"\nstratum:", "\nstratum-search:", "\nstratum-restore:"} {
		if strings.Contains(values, gone) {
			t.Errorf("values.yaml carries %q\n--- values.yaml ---\n%s", gone, values)
		}
	}
}

// In the one-namespace layout every tenant's Stratum is in that namespace,
// told apart by its name.
func TestEachTenantsStratumInTheOneNamespace(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "workloads",
		Tenants:   []string{"acme"},
		Topology:  &protoOperator.Topology{KernelNodes: 1},
	})
	for _, name := range []string{"stratum-acme", "stratum-people"} {
		ss := chartFile(t, charts, "templates/"+name+"/statefulset.yaml")
		if !strings.Contains(ss, "name: "+name+"\n  namespace: {{ .Values.global.namespace }}\n") {
			t.Errorf("%s not in the chart's namespace\n--- statefulset ---\n%s", name, ss)
		}
	}
}

// topology.stratum_members sets every tenant's member count. It is
// deployment-wide: nothing in operator.yaml names a tenant's count.
func TestStratumMembersSetsEveryTenantsMemberCount(t *testing.T) {
	cfg := stratumDeploymentConfig()
	cfg.Topology.StratumMembers = 3
	charts := generateTestChart(t, cfg)
	for _, name := range []string{"stratum-acme", "stratum-beta", "stratum-people"} {
		ss := chartFile(t, charts, "templates/"+name+"/statefulset.yaml")
		if !strings.Contains(ss, "replicas: 3\n") {
			t.Errorf("%s replicas != 3\n--- statefulset ---\n%s", name, ss)
		}
		for i := range 3 {
			chartFile(t, charts, fmt.Sprintf("templates/%s/configmap-%d.yaml", name, i))
		}
	}
}

// A tenant's members spread across availability zones: a topology spread on
// topology.kubernetes.io/zone, ScheduleAnyway so a one-zone cluster still
// schedules them. Nothing tells a pod its zone: STRATUM_ZONE is not rendered
// (env comes from the uni-config, and a pod's zone is not in it; Jody,
// 2026-11-03), so backups are not zone-aware yet. One member has nothing to
// spread.
func TestStratumSpreadsAcrossZones(t *testing.T) {
	cfg := stratumDeploymentConfig()
	cfg.Topology.StratumMembers = 3
	ss := chartFile(t, generateTestChart(t, cfg), "templates/stratum-acme/statefulset.yaml")
	want := `      topologySpreadConstraints:
      - maxSkew: 1
        topologyKey: topology.kubernetes.io/zone
        whenUnsatisfiable: ScheduleAnyway
        labelSelector:
          matchLabels:
            app: stratum-acme
`
	if !strings.Contains(ss, want) {
		t.Errorf("stratum-acme does not spread across zones\n--- statefulset ---\n%s", ss)
	}
	if strings.Contains(ss, "STRATUM_ZONE") {
		t.Errorf("stratum-acme is told its zone by env\n--- statefulset ---\n%s", ss)
	}

	one := chartFile(t, generateTestChart(t, stratumDeploymentConfig()), "templates/stratum-acme/statefulset.yaml")
	if strings.Contains(one, "topologySpreadConstraints") {
		t.Errorf("a one-member stratum renders a zone spread\n--- statefulset ---\n%s", one)
	}
}

// Each tenant's seed list names every member of its own Stratum, in full and
// in ordinal order, at the member port: in the tenant's namespace in a
// deployment, in the one namespace otherwise.
func TestStratumSeedMembers(t *testing.T) {
	cfg := stratumDeploymentConfig()
	cfg.Topology.StratumMembers = 2
	for tenant, want := range map[string][]string{
		"acme": {
			"stratum-acme-0.stratum-acme.tac-prod-a1b2c3d4.svc.cluster.local:5001",
			"stratum-acme-1.stratum-acme.tac-prod-a1b2c3d4.svc.cluster.local:5001",
		},
		"people": {
			"stratum-people-0.stratum-people.tac-prod-00000001.svc.cluster.local:5001",
			"stratum-people-1.stratum-people.tac-prod-00000001.svc.cluster.local:5001",
		},
	} {
		if got := StratumSeedMembers(cfg, tenant); !reflect.DeepEqual(got, want) {
			t.Errorf("StratumSeedMembers(%s) = %v, want %v", tenant, got, want)
		}
	}
	one := &protoOperator.Config{Namespace: "workloads", Tenants: []string{"acme"}}
	if got, want := StratumSeedMembers(one, "acme"), []string{"stratum-acme-0.stratum-acme.workloads.svc.cluster.local:5001"}; !reflect.DeepEqual(got, want) {
		t.Errorf("one namespace: StratumSeedMembers(acme) = %v, want %v", got, want)
	}
	if got, want := StratumTenants(cfg), []string{"acme", "beta", "people"}; !reflect.DeepEqual(got, want) {
		t.Errorf("StratumTenants = %v, want %v", got, want)
	}
}

// stratum_members is 1 to 64 (kernel carries at most 64 seed members a
// tenant); generation refuses anything else rather than render a Stratum
// kernel cannot seed.
func TestStratumMembersOutOfRangeFailsGeneration(t *testing.T) {
	for _, n := range []int32{-1, 65} {
		cfg := stratumDeploymentConfig()
		cfg.Topology.StratumMembers = n
		if _, err := New("test", "1.2", nil, nil, nil).Generate(cfg, 1, false); err == nil || !strings.Contains(err.Error(), "stratum_members") {
			t.Errorf("stratum_members %d: err = %v, want it refused", n, err)
		}
	}
}

func generateTestChart(t *testing.T, cfg *protoOperator.Config) *Charts {
	t.Helper()
	return generateTestChartWithTenantOwned(t, cfg, nil)
}

// generateTestChartWithTenantOwned is generateTestChart for a fleet where some
// services carry registry.json's (spec.service).tenant_owned annotation.
func generateTestChartWithTenantOwned(t *testing.T, cfg *protoOperator.Config, tenantOwned map[string]bool) *Charts {
	t.Helper()
	return generateTestChartWithPin(t, cfg, tenantOwned, nil)
}

// generateTestChartWithPin adds the (spec.service).pinned_tenant half: some of
// those tenant-owned services are pinned to a single tenant.
func generateTestChartWithPin(t *testing.T, cfg *protoOperator.Config, tenantOwned map[string]bool, pinnedTenant map[string]string) *Charts {
	t.Helper()
	charts, err := New("test", "1.2", nil, tenantOwned, pinnedTenant).Generate(cfg, 1, false)
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	return charts
}

func chartFile(t *testing.T, charts *Charts, path string) string {
	t.Helper()
	data, ok := charts.Files[path]
	if !ok {
		t.Fatalf("generated chart missing %s", path)
	}
	return string(data)
}

// TestPVCDeploymentsUseRecreateStrategy guards a deadlock: a Deployment that owns a
// ReadWriteOnce PVC must use strategy Recreate. With the default RollingUpdate, k8s
// starts the replacement pod before terminating the old one; on a single node both
// mount the same volume and the old pod still holds the data-dir lock, so the new pod
// never becomes Ready and the old one is never torn down. Observed live on eventbus,
// whose replacement pod CrashLooped on Kafka's data-dir lock for hours while the old
// pod kept serving.
func TestPVCDeploymentsUseRecreateStrategy(t *testing.T) {
	src, err := os.ReadFile("generator.go")
	if err != nil {
		t.Fatalf("read generator.go: %v", err)
	}
	body := string(src)
	if !strings.Contains(body, `strategy = "  strategy:\n    type: Recreate\n"`) {
		t.Error("PVC-owning Deployments must set strategy: Recreate — the RollingUpdate default deadlocks on a ReadWriteOnce volume")
	}
	if !strings.Contains(body, "if svc.HasPVC {") {
		t.Error("the Recreate strategy must be gated on svc.HasPVC")
	}
}

// TestProbesQueryGRPCHealthOnPlaintextPort guards two defects that each shipped once.
//
// (1) tcpSocket probes stay true while a service's guts are dead — a wedged eventbus
// sat 1/1 Ready through drill 7 because port 8443 still accepted connections. Only a
// grpc.health.v1 query reflects handler health. schematic.livenessProbe is the one
// deliberate tcpSocket helper (see TestLivenessDoesNotDependOnDependencies).
//
// (2) The probe must target the PLAINTEXT health port 8444, never the TLS service
// ports. The kubelet's gRPC probe cannot speak TLS, so probing 5000/8443 times out on
// every request; doing that restarted all 12 services twice before it was reverted.
//
// timeoutSeconds must stay above the k8s default of 1: a health RPC the application
// must answer needs more budget than a kernel-level TCP accept, and at 1s the JVM
// services were killed 3 times in 28 minutes by spurious liveness failures.
func TestProbesQueryGRPCHealthOnPlaintextPort(t *testing.T) {
	src, err := os.ReadFile("generator.go")
	if err != nil {
		t.Fatalf("read generator.go: %v", err)
	}
	body := string(src)

	for _, probe := range []string{
		"schematic.grpcProbe5000", "schematic.startupProbe5000",
		"schematic.grpcProbe8443", "schematic.startupProbe8443",
	} {
		if !strings.Contains(body, probe) {
			t.Errorf("probe helper %q is missing", probe)
		}
	}
	// No readiness or startup probe helper may fall back to a TCP check.
	probeRegion := body
	if i := strings.Index(probeRegion, `"schematic.grpcProbe5000"`); i >= 0 {
		if j := strings.Index(probeRegion[i:], `"schematic.imagePullSecrets"`); j > 0 {
			probeRegion = probeRegion[i : i+j]
		}
	}
	// schematic.livenessProbe (doc comment and body) is the deliberate exception.
	if i := strings.Index(probeRegion, "{{/*\nLiveness probe for every workload"); i >= 0 {
		liveness := probeHelperBody(t, probeRegion, "schematic.livenessProbe")
		probeRegion = probeRegion[:i] + probeRegion[strings.Index(probeRegion, liveness)+len(liveness):]
	}
	if strings.Contains(probeRegion, "tcpSocket") {
		t.Error("probe helpers must not use tcpSocket — a TCP accept stays true while the service is dead")
	}
	if strings.Contains(probeRegion, "grpc:\n  port: 8443") || strings.Contains(probeRegion, "grpc:\n  port: 5000") {
		t.Error("grpc probes must target the plaintext health port 8444 — the kubelet cannot probe a TLS port")
	}
	if !strings.Contains(probeRegion, "timeoutSeconds: 5") {
		t.Error("grpc probes need timeoutSeconds above the 1s default, or JVM services flap")
	}
}

// TestPVCPodsSetFsGroupSoNonRootCanWrite guards a defect that kept the fleet's
// event bus dead while every probe reported it healthy.
//
// A freshly provisioned PersistentVolume is root:root 0755. eventbus runs as the
// distroless `nonroot` user (65532), so it could not create
// /app/data/__cluster_metadata-0 and its embedded Kafka broker failed to format
// KRaft storage on every single attempt. It was on retry 131 when this was
// found; stratum and timedb had spent that whole time logging "Kafka not yet
// initialized".
//
// Nothing caught it because the pod's probes only ask whether the gRPC health
// endpoint answers, and it did.
//
// fsGroup must be gated on HasPVC and applied by BOTH renderers -- the
// Deployment and the StatefulSet path -- or whichever one a service happens to
// use decides whether its volume is writable. (A third, the text/template
// deploymentTmpl, rendered nothing and is gone, #17.)
func TestPVCPodsSetFsGroupSoNonRootCanWrite(t *testing.T) {
	src, err := os.ReadFile("generator.go")
	if err != nil {
		t.Fatalf("read generator.go: %v", err)
	}
	body := string(src)

	if !strings.Contains(body, "func pvcFsGroupLines(svc serviceSpec) string {") {
		t.Fatal("pvcFsGroupLines is gone; a PVC pod's volume is root-owned and a non-root container cannot write to it")
	}
	if !strings.Contains(body, "%s      containers:") {
		t.Error("the buffer-built Deployment must emit the fsGroup securityContext before containers:")
	}
	if !strings.Contains(body, "pvcFsGroupLines(svc)") {
		t.Error("the buffer-built Deployment must call pvcFsGroupLines")
	}
	if strings.Count(body, "pvcFsGroupLines(svc)") < 2 {
		t.Error("the StatefulSet path must call pvcFsGroupLines too")
	}
	if strings.Contains(body, "deploymentTmpl") {
		t.Error("a templated Deployment renderer is back: it must set fsGroup for PVC-owning pods too")
	}
	if !strings.Contains(body, "if !svc.HasPVC {\n\t\treturn \"\"\n\t}") {
		t.Error("fsGroup must be gated on HasPVC — pods with no volume have nothing to chgrp")
	}
}

// TestAppServicesRenderWithoutAPlatformProtoField is the point of app_services.
//
// Every other replica count on Topology is a fixed proto field, so before this
// an application could not declare a service without editing the PLATFORM's
// operator.proto — and proto3 offers no way to add a field to a message owned by
// another repo. echo, a sample service, had to take field 17 there just to be
// deployable, which is the clearest evidence that "schematic is the reusable
// base" was not yet true.
//
// A service named only in the app's own config must now produce a full workload
// with no platform proto change at all.
func TestAppServicesRenderWithoutAPlatformProtoField(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes: 1,
			AppServices: map[string]int32{"widgeter": 2},
		},
	})

	dep := chartFile(t, charts, "templates/widgeter/deployment.yaml")
	if !strings.Contains(dep, "widgeter") {
		t.Errorf("app service produced no Deployment naming it:\n%s", dep)
	}
	if _, ok := charts.Files["templates/widgeter/service-0.yaml"]; !ok {
		t.Error("app service produced no Service; it would be unreachable in-cluster")
	}
	// A count of 0 means "not deployed" — presence with a positive count is the
	// enablement, so an app service needs no parallel optional_services flag.
	off := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes: 1,
			AppServices: map[string]int32{"widgeter": 0},
		},
	})
	for path := range off.Files {
		if strings.Contains(path, "widgeter") {
			t.Errorf("app service with 0 replicas still rendered %s", path)
		}
	}
}

// The app_services path must produce the SAME workload as the fixed-field path
// it replaces.
//
// echo is the only service that exists both ways: it has a legacy echo_nodes
// field and it is the model the app-service block was written from. Rendering it
// each way and diffing is the strongest available check that an application
// declaring a service by name gets what a platform service gets — without
// having to deploy one first.
//
// Any difference other than the source of the replica count is a bug in the
// generic path.
func TestAppServiceRendersIdenticallyToTheFixedFieldPath(t *testing.T) {
	viaField := generateTestChart(t, &protoOperator.Config{
		Namespace:        "schematic",
		Topology:         &protoOperator.Topology{KernelNodes: 1, EchoNodes: 1},
		OptionalServices: &protoOperator.OptionalServices{Echo: true},
	})
	viaMap := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{KernelNodes: 1,
			AppServices: map[string]int32{"echo": 1}},
	})

	// Without this the whole comparison passes vacuously when neither rendering
	// emits echo at all — which is exactly how a "both paths agree" test lies.
	compared := 0
	for path, want := range viaField.Files {
		if !strings.HasPrefix(path, "templates/echo/") {
			continue
		}
		compared++
		got, ok := viaMap.Files[path]
		if !ok {
			t.Errorf("app_services did not produce %s, which the fixed field does", path)
			continue
		}
		if string(got) != string(want) {
			t.Errorf("%s differs between the two paths:\n--- via echo_nodes ---\n%s\n--- via app_services ---\n%s",
				path, want, got)
		}
	}
	if compared == 0 {
		t.Fatal("neither path rendered any echo templates; the comparison proved nothing")
	}

	// And the reverse: no extra files the fixed path does not create.
	for path := range viaMap.Files {
		if !strings.HasPrefix(path, "templates/echo/") {
			continue
		}
		if _, ok := viaField.Files[path]; !ok {
			t.Errorf("app_services produced %s that the fixed field does not", path)
		}
	}
}

// TestEveryWorkloadToleratesTheArmTaint guards the toleration that lets this
// fleet schedule at all.
//
// The whole fleet is arm64 by design (control/GKE.md: t2a Spot nodes) and GKE
// taints Arm nodes kubernetes.io/arch=arm64:NoSchedule. Missing the toleration
// is invisible until a node is REPLACED — a running pod is not evicted when its
// node gains a NoSchedule taint — so it stays latent until the worst moment.
//
// It surfaced on a Spot preemption: the replacement node carried the taint and
// 14 of 15 pods went Pending with "1 node(s) had untolerated taint(s)" while the
// node sat at 25% CPU. The single pod that stayed up was cert-manager's
// acme-solver, which ships this toleration itself.
func TestEveryWorkloadToleratesTheArmTaint(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes:   1,
			OpaNodes:      1,
			GatewayNodes:  1,
			EventbusNodes: 1,
			AppServices:   map[string]int32{"echo": 1},
		},
	})

	checked := 0
	for path, body := range charts.Files {
		if !strings.HasSuffix(path, "/deployment.yaml") && !strings.HasSuffix(path, "/statefulset.yaml") {
			continue
		}
		checked++
		text := string(body)
		if !strings.Contains(text, "key: kubernetes.io/arch") ||
			!strings.Contains(text, "value: arm64") ||
			!strings.Contains(text, "effect: NoSchedule") {
			t.Errorf("%s has no arm64 toleration; it cannot schedule on a tainted Arm node\n%s", path, text)
		}
	}
	if checked == 0 {
		t.Fatal("guard: no workload manifests were examined")
	}
}

// TestMultiReplicaServicesAskToSpreadAcrossNodes pins the anti-affinity that
// makes replica count mean something.
//
// Three kernels or a tenant's three stratum members stacked on one node
// survive nothing, and
// their Hazelcast members would share exactly the fate they exist to be
// independent of. The rule is PREFERRED, not required: with more replicas than
// nodes a required rule leaves pods Pending forever, and redundancy that cannot
// schedule is worse than co-location.
func TestMultiReplicaServicesAskToSpreadAcrossNodes(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Tenants:   []string{"acme"},
		Topology: &protoOperator.Topology{
			KernelNodes:    3,
			OpaNodes:       1,
			StratumMembers: 3,
		},
	})

	for _, path := range []string{
		"templates/kernel/statefulset.yaml",
		"templates/stratum-acme/statefulset.yaml",
	} {
		body := chartFile(t, charts, path)
		for _, want := range []string{
			"podAntiAffinity",
			"preferredDuringSchedulingIgnoredDuringExecution",
			"topologyKey: kubernetes.io/hostname",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s missing %q — replicas would stack on one node\n%s", path, want, body)
			}
		}
		if strings.Contains(body, "requiredDuringSchedulingIgnoredDuringExecution") {
			t.Errorf("%s uses a REQUIRED anti-affinity rule; with replicas > nodes that leaves pods Pending forever", path)
		}
	}

	// A single-replica service gains nothing from the rule and should not carry it.
	single := chartFile(t, charts, "templates/opa/deployment.yaml")
	if strings.Contains(single, "podAntiAffinity") {
		t.Errorf("a 1-replica service should not carry anti-affinity\n%s", single)
	}
}

// A StatefulSet owns its volume through a volumeClaimTemplate, which is exactly
// the case that was missing fsGroup: the Deployment path called
// pvcFsGroupLines and the StatefulSet path did not, so kernel and stratum (then
// the shared one, with volumes) were the only two services that could not write
// to their own disk. redo is the other StatefulSet with a volume now.
//
// It failed silently for as long as it existed. Kernel's persistence layer logs
// a WARN and returns -- "Failed to persist kernel disk snapshot to
// /app/data/kernel: AccessDeniedException" -- so every probe passed, the fleet
// was healthy, and the config state simply never reached the disk. Turn-down
// then looked like it was destroying state that had in fact never been written.
func TestStatefulSetsCanWriteToTheirOwnVolume(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes: 3,
			OpaNodes:    1,
		},
	})

	for _, path := range []string{
		"templates/kernel/statefulset.yaml",
		"templates/redo/statefulset.yaml",
	} {
		body := chartFile(t, charts, path)
		if !strings.Contains(body, "volumeClaimTemplates") {
			t.Fatalf("%s has no volumeClaimTemplates — this test is asserting against the wrong file", path)
		}
		if !strings.Contains(body, "fsGroup: 65532") {
			t.Errorf("%s mounts a PVC but sets no fsGroup; a distroless nonroot image cannot write to a root-owned volume\n%s", path, body)
		}
	}
}

// TestKernelStatefulSetStartsPodsOneAtATime: kernel's state lives only in
// memory, replicated between members. With Parallel pod management every
// missing kernel pod is created at once — the 0→3 scale on 2026-09-23 put the
// whole cluster up together with nobody holding state. OrderedReady does not
// create pod N+1 until pod N is Running and Ready.
func TestKernelStatefulSetStartsPodsOneAtATime(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology:  &protoOperator.Topology{KernelNodes: 3},
	})

	ss := chartFile(t, charts, "templates/kernel/statefulset.yaml")
	if !strings.Contains(ss, "podManagementPolicy: OrderedReady") {
		t.Errorf("kernel StatefulSet must use OrderedReady pod management:\n%s", ss)
	}
}

// TestKernelMountsTheConfigOverrideWithoutOwningIt: the kill switches write
// ConfigMap kernel-config-override at runtime and kernel polls it, so every
// kernel pod mounts it — optional, so a fleet that never flipped a switch still
// starts — while the chart renders no such ConfigMap (a helm upgrade would
// otherwise reset a switch someone flipped) and no checksum covers it (a flip
// would otherwise roll kernel, which is what the runtime path exists to avoid).
func TestKernelMountsTheConfigOverrideWithoutOwningIt(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology:  &protoOperator.Topology{KernelNodes: 3},
	})

	ss := chartFile(t, charts, "templates/kernel/statefulset.yaml")
	for _, want := range []string{
		"        - name: config-override\n          mountPath: /config-override\n          readOnly: true\n",
		"      - name: config-override\n        configMap:\n          name: kernel-config-override\n          optional: true\n",
	} {
		if !strings.Contains(ss, want) {
			t.Errorf("kernel StatefulSet is missing\n%s\nin:\n%s", want, ss)
		}
	}
	for _, line := range strings.Split(ss, "\n") {
		if strings.Contains(line, "checksum/") && strings.Contains(line, "override") {
			t.Errorf("a checksum covers the override, so a flip would roll kernel: %s", line)
		}
	}
	for name, body := range charts.Files {
		if strings.Contains(string(body), "kind: ConfigMap") && strings.Contains(string(body), "name: kernel-config-override") {
			t.Errorf("%s renders ConfigMap kernel-config-override; the chart must only reference it", name)
		}
	}
	if strings.Contains(chartFile(t, charts, "templates/stratum-people/statefulset.yaml"), "config-override") {
		t.Error("only kernel reads the override; stratum must not mount it")
	}
}

// TestKeyMaterialConfigsArePackagedAsSecrets: kernel's per-node config carries
// the node TLS key and its signing CA key, and gateway's carries the external
// TLS key. Both were
// packaged as ConfigMaps, which are not treated as secret data by Kubernetes —
// no encryption-at-rest by default, and readable by anything with configmap get.
func TestKeyMaterialConfigsArePackagedAsSecrets(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes:  3,
			GatewayNodes: 1,
			OpaNodes:     1,
		},
	})

	for _, tc := range []struct {
		svc      string
		replicas int
	}{
		{"kernel", 3},
		{"gateway", 1},
	} {
		for i := range tc.replicas {
			if _, ok := charts.Files[fmt.Sprintf("templates/%s/configmap-%d.yaml", tc.svc, i)]; ok {
				t.Errorf("%s config %d is still emitted as a ConfigMap; it holds private key material", tc.svc, i)
			}
			raw, ok := charts.Files[fmt.Sprintf("templates/%s/secret-%d.yaml", tc.svc, i)]
			if !ok {
				t.Errorf("generated chart has no templates/%s/secret-%d.yaml", tc.svc, i)
				continue
			}
			secret := string(raw)
			for _, want := range []string{"kind: Secret", "type: Opaque", "stringData:", "config.yaml:"} {
				if !strings.Contains(secret, want) {
					t.Errorf("%s secret-%d missing %q\n--- secret ---\n%s", tc.svc, i, want, secret)
				}
			}
			if strings.Contains(secret, "kind: ConfigMap") {
				t.Errorf("%s secret-%d is a ConfigMap\n--- secret ---\n%s", tc.svc, i, secret)
			}
		}
	}

	// The workloads must mount the Secret, not a ConfigMap of the same name.
	statefulSet := chartFile(t, charts, "templates/kernel/statefulset.yaml")
	for i := range 3 {
		want := fmt.Sprintf("- name: config-%d\n        secret:\n          secretName: kernel-%d-config", i, i)
		if !strings.Contains(statefulSet, want) {
			t.Errorf("kernel StatefulSet does not mount config-%d from a Secret\n--- statefulset ---\n%s", i, statefulSet)
		}
	}
	for i := range 3 {
		if strings.Contains(statefulSet, fmt.Sprintf("configMap:\n          name: kernel-%d-config", i)) {
			t.Errorf("kernel StatefulSet still mounts config-%d from a ConfigMap\n--- statefulset ---\n%s", i, statefulSet)
		}
	}
	for _, svc := range []string{"gateway"} {
		deployment := chartFile(t, charts, fmt.Sprintf("templates/%s/deployment.yaml", svc))
		want := fmt.Sprintf("- name: config\n        secret:\n          secretName: %s0-config", svc)
		if !strings.Contains(deployment, want) {
			t.Errorf("%s Deployment does not mount its config from a Secret\n--- deployment ---\n%s", svc, deployment)
		}
		if strings.Contains(deployment, fmt.Sprintf("configMap:\n          name: %s0-config", svc)) {
			t.Errorf("%s Deployment still mounts its config from a ConfigMap\n--- deployment ---\n%s", svc, deployment)
		}
	}

	// A service with no key material in its config stays a ConfigMap.
	opa := chartFile(t, charts, "templates/opa/configmap-0.yaml")
	if !strings.Contains(opa, "kind: ConfigMap") {
		t.Errorf("opa config should still be a ConfigMap\n--- configmap ---\n%s", opa)
	}
}

// TestWriteToDiskRemovesSupersededConfigMapTemplate: an output directory
// generated before the key-material configs moved to Secrets still holds
// templates/kernel/configmap-0.yaml. Nothing else prunes that directory, and
// helm would apply the stale ConfigMap alongside the new Secret.
func TestWriteToDiskRemovesSupersededConfigMapTemplate(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "schematic", "templates", "kernel", "configmap-0.yaml")
	if err := os.MkdirAll(filepath.Dir(stale), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("kind: ConfigMap\n"), 0644); err != nil {
		t.Fatal(err)
	}

	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology:  &protoOperator.Topology{KernelNodes: 1},
	})
	if err := New("test", "1.2", nil, nil, nil).WriteToDisk(charts, dir); err != nil {
		t.Fatalf("WriteToDisk() error = %v", err)
	}

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale kernel configmap-0.yaml still on disk (stat err = %v)", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "schematic", "templates", "kernel", "secret-0.yaml")); err != nil {
		t.Errorf("kernel secret-0.yaml not written: %v", err)
	}
}

// TestChartLabelsWorkloadsWithTheOperatorManagedByValue guards the contract the
// reconciler's stale-deployment pruning selects on. Helm 3 does not set
// app.kubernetes.io/managed-by by itself, so the value is whatever this chart's
// helper writes -- and the reconciler must select on exactly that.
func TestChartLabelsWorkloadsWithTheOperatorManagedByValue(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes:  1,
			GatewayNodes: 1,
		},
	})

	want := ManagedByLabel + ": " + ManagedByValue
	helpers := chartFile(t, charts, "templates/_helpers.tpl")
	if !strings.Contains(helpers, want) {
		t.Fatalf("_helpers.tpl missing %q\n--- helpers ---\n%s", want, helpers)
	}
	if strings.Contains(helpers, ManagedByLabel+": Helm") {
		t.Fatalf("_helpers.tpl still labels resources managed-by Helm:\n%s", helpers)
	}

	// Every workload pulls the label in via the shared helper.
	for _, path := range []string{
		"templates/kernel/statefulset.yaml",
		"templates/gateway/deployment.yaml",
	} {
		body := chartFile(t, charts, path)
		if !strings.Contains(body, `include "schematic.labels"`) {
			t.Fatalf("%s does not include the schematic.labels helper:\n%s", path, body)
		}
	}
}

// TestWriteToDiskWritesChartFilesPrivate: the rendered chart holds the GitLab
// registry token (templates/registry-secret.yaml) and the service configs
// carrying kernel's and gateway's private keys (templates/<svc>/secret-N.yaml).
// Every file was written 0644, so all of that was world-readable on the
// operator host. It also has to tighten a file already on disk: the tree is
// routinely regenerated in place and os.WriteFile leaves an existing file's
// mode alone, so a chart first rendered by a pre-fix binary would stay 0644.
func TestWriteToDiskWritesChartFilesPrivate(t *testing.T) {
	dir := t.TempDir()
	preExisting := filepath.Join(dir, "schematic", "templates", "registry-secret.yaml")
	if err := os.MkdirAll(filepath.Dir(preExisting), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(preExisting, []byte("kind: Secret\n"), 0644); err != nil {
		t.Fatal(err)
	}

	charts := generateTestChart(t, &protoOperator.Config{
		Namespace:           "schematic",
		GitlabRegistryToken: "glpat-not-a-real-token",
		Topology: &protoOperator.Topology{
			KernelNodes: 1,
		},
	})
	if _, ok := charts.Files["templates/registry-secret.yaml"]; !ok {
		t.Fatal("generated chart has no templates/registry-secret.yaml — test would not cover the token")
	}
	if _, ok := charts.Files["templates/kernel/secret-0.yaml"]; !ok {
		t.Fatal("generated chart has no templates/kernel/secret-0.yaml — test would not cover key material")
	}

	if err := New("test", "1.2", nil, nil, nil).WriteToDisk(charts, dir); err != nil {
		t.Fatalf("WriteToDisk() error = %v", err)
	}

	for relPath := range charts.Files {
		info, err := os.Stat(filepath.Join(dir, "schematic", relPath))
		if err != nil {
			t.Errorf("stat %s: %v", relPath, err)
			continue
		}
		if got := info.Mode().Perm(); got != 0600 {
			t.Errorf("%s mode = %#o, want 0600 (the chart tree carries the registry token and kernel's private keys)", relPath, got)
		}
	}
}

// TestTenantOwnedServiceRendersOneWorkloadPerTenant is the chart half of goal A
// item 4: a service registry.json marks (spec.service).tenant_owned gets one
// Deployment and one ServiceAccount per tenant, named "<svc>-<tenant>", instead
// of one shared instance for the whole cluster.
func TestTenantOwnedServiceRendersOneWorkloadPerTenant(t *testing.T) {
	charts := generateTestChartWithTenantOwned(t, &protoOperator.Config{
		Namespace: "schematic",
		Tenants:   []string{"acme", "beta"},
		Topology: &protoOperator.Topology{
			KernelNodes:  1,
			GatewayNodes: 1,
			AppServices:  map[string]int32{"docmanager": 1, "tasks": 1},
		},
	}, map[string]bool{"docmanager": true})

	// The shared service the cluster also runs is untouched: still one instance
	// under its bare name, and no per-tenant object anywhere.
	if _, ok := charts.Files["templates/tasks/deployment.yaml"]; !ok {
		t.Fatalf("shared app service tasks lost its deployment; files: %v", chartFileNames(charts))
	}
	for _, tenant := range []string{"acme", "beta"} {
		if _, ok := charts.Files[fmt.Sprintf("templates/tasks-%s/deployment.yaml", tenant)]; ok {
			t.Errorf("tasks is not tenant_owned but got a per-tenant deployment for %q", tenant)
		}
	}

	// The tenant-owned service is deployed once per tenant, and NOT once under
	// its bare name.
	if _, ok := charts.Files["templates/docmanager/deployment.yaml"]; ok {
		t.Errorf("tenant-owned docmanager still rendered a shared deployment; the tenants collapsed into one")
	}
	for _, tenant := range []string{"acme", "beta"} {
		name := "docmanager-" + tenant

		dep := chartFile(t, charts, fmt.Sprintf("templates/%s/deployment.yaml", name))
		if !strings.Contains(dep, "name: "+name+"0") {
			t.Errorf("%s deployment is not named %s0\n--- deployment ---\n%s", name, name, dep)
		}
		// It runs as its own ServiceAccount — the one the kernel delegate for
		// (docmanager, /tenants/<tenant>) matches on.
		if !strings.Contains(dep, "serviceAccountName: "+name) {
			t.Errorf("%s deployment does not run as service account %q\n--- deployment ---\n%s", name, name, dep)
		}
		// Same image for every tenant: instances differ in identity, not build.
		if !strings.Contains(dep, fmt.Sprintf(`image: {{ index .Values "%s" "image" }}`, name)) {
			t.Errorf("%s deployment image ref is not the hyphen-safe values lookup\n--- deployment ---\n%s", name, dep)
		}

		sa := chartFile(t, charts, fmt.Sprintf("templates/%s/serviceaccount.yaml", name))
		if !strings.Contains(sa, "name: "+name) {
			t.Errorf("%s serviceaccount is not named %q\n--- serviceaccount ---\n%s", name, name, sa)
		}

		// values.yaml must carry the per-instance key the templates look up,
		// and the configmap must reach it through index (a dashed key is not
		// addressable as .Values.docmanager-acme.config).
		values := chartFile(t, charts, "values.yaml")
		if !strings.Contains(values, name+":") {
			t.Errorf("values.yaml missing the %q key\n--- values.yaml ---\n%s", name, values)
		}
		// Its one replica's config is its own, <instance>0 (BootstrapPods).
		if !strings.Contains(values, "\n"+name+"0:\n  config: \"\"\n") {
			t.Errorf("values.yaml has no %s0 config placeholder\n--- values.yaml ---\n%s", name, values)
		}
		cm := chartFile(t, charts, fmt.Sprintf("templates/%s/configmap-0.yaml", name))
		if !strings.Contains(cm, fmt.Sprintf(`index .Values "%s0" "config"`, name)) {
			t.Errorf("%s configmap does not reference its own config value\n--- configmap ---\n%s", name, cm)
		}
	}

	// The reconciler prunes deployments not in this set; per-tenant workloads
	// have to be in it or every reconcile would delete them.
	names := New("test", "1.2", nil, map[string]bool{"docmanager": true}, nil).ExpectedDeploymentNames(&protoOperator.Config{
		Namespace: "schematic",
		Tenants:   []string{"acme", "beta"},
		Topology: &protoOperator.Topology{
			KernelNodes:  1,
			GatewayNodes: 1,
			AppServices:  map[string]int32{"docmanager": 1, "tasks": 1},
		},
	}, 1)
	for _, want := range []string{"docmanager-acme0", "docmanager-beta0", "tasks0"} {
		if !names[want] {
			t.Errorf("ExpectedDeploymentNames missing %q: %v", want, names)
		}
	}
	if names["docmanager0"] {
		t.Errorf("ExpectedDeploymentNames still expects the collapsed docmanager0: %v", names)
	}
}

// TestPinnedTenantOwnedServiceRendersOneWorkload covers the other cardinality
// (spec.service) can declare: a tenant-owned service that also carries
// pinned_tenant is ONE instance, in that tenant, however many tenants the
// cluster lists. A service whose rows are keyed by something other than the
// tenant — one row per person, not per company — is split in half by the
// per-tenant replication tenant_owned alone gives it.
func TestPinnedTenantOwnedServiceRendersOneWorkload(t *testing.T) {
	cfg := &protoOperator.Config{
		Namespace: "schematic",
		Tenants:   []string{"acme", "beta", "people"},
		Topology: &protoOperator.Topology{
			KernelNodes:  1,
			GatewayNodes: 1,
			AppServices:  map[string]int32{"profile": 1, "docmanager": 1},
		},
	}
	charts := generateTestChartWithPin(t, cfg,
		map[string]bool{"profile": true, "docmanager": true},
		map[string]string{"profile": "people"})

	// The pinned service exists exactly once, in the tenant it names.
	dep := chartFile(t, charts, "templates/profile-people/deployment.yaml")
	if !strings.Contains(dep, "serviceAccountName: profile-people") {
		t.Errorf("pinned profile does not run as service account profile-people\n--- deployment ---\n%s", dep)
	}
	if _, ok := charts.Files["templates/profile/deployment.yaml"]; ok {
		t.Errorf("pinned profile also rendered a shared deployment")
	}
	for _, tenant := range []string{"acme", "beta"} {
		if _, ok := charts.Files[fmt.Sprintf("templates/profile-%s/deployment.yaml", tenant)]; ok {
			t.Errorf("pinned profile rendered an instance for tenant %q as well", tenant)
		}
	}

	// The unpinned tenant-owned service in the same cluster is unaffected: one
	// instance per configured tenant, exactly as before.
	for _, tenant := range []string{"acme", "beta", "people"} {
		if _, ok := charts.Files[fmt.Sprintf("templates/docmanager-%s/deployment.yaml", tenant)]; !ok {
			t.Errorf("unpinned tenant-owned docmanager lost its %q instance; files: %v", tenant, chartFileNames(charts))
		}
	}

	// The reconciler prunes what ExpectedDeploymentNames does not list, so the
	// single pinned workload has to be in it and the per-tenant ones must not.
	names := New("test", "1.2", nil,
		map[string]bool{"profile": true, "docmanager": true},
		map[string]string{"profile": "people"}).ExpectedDeploymentNames(cfg, 1)
	if !names["profile-people0"] {
		t.Errorf("ExpectedDeploymentNames missing profile-people0: %v", names)
	}
	for _, unwanted := range []string{"profile0", "profile-acme0", "profile-beta0"} {
		if names[unwanted] {
			t.Errorf("ExpectedDeploymentNames expects %q for a pinned service: %v", unwanted, names)
		}
	}
}

// TestPinnedTenantNotConfiguredFailsGeneration: a pin names where the service's
// one instance lives, so a pin to a tenant the config does not list has no
// honest rendering — dropping the service silently would take it out of the
// fleet, and rendering it anyway would give it an identity kernel mints for
// nobody. Reconciliation fails instead.
func TestPinnedTenantNotConfiguredFailsGeneration(t *testing.T) {
	_, err := New("test", "1.2", nil,
		map[string]bool{"profile": true},
		map[string]string{"profile": "people"}).Generate(&protoOperator.Config{
		Namespace: "schematic",
		Tenants:   []string{"acme", "beta"},
		Topology: &protoOperator.Topology{
			KernelNodes:  1,
			GatewayNodes: 1,
			AppServices:  map[string]int32{"profile": 1},
		},
	}, 1, false)
	if err == nil {
		t.Fatal("Generate accepted a service pinned to a tenant config.tenants does not list")
	}
	for _, want := range []string{"profile", "people", "pinned_tenant"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err.Error(), want)
		}
	}
}

// TestTenantOwnedServiceWithNoTenantsRendersNothing pins the degenerate case: a
// tenant-owned service in a cluster that lists no tenants has no instance to
// deploy, rather than silently falling back to one shared instance.
func TestTenantOwnedServiceWithNoTenantsRendersNothing(t *testing.T) {
	charts := generateTestChartWithTenantOwned(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes:  1,
			GatewayNodes: 1,
			AppServices:  map[string]int32{"docmanager": 1},
		},
	}, map[string]bool{"docmanager": true})

	for path := range charts.Files {
		if strings.HasPrefix(path, "templates/docmanager") {
			t.Errorf("tenant-owned docmanager rendered %q with no tenants configured", path)
		}
	}
}

func chartFileNames(charts *Charts) []string {
	names := make([]string, 0, len(charts.Files))
	for name := range charts.Files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// TestPersonalauthRendersNowhere pins personalauth's retirement: it went to the
// boneyard, tacplus-dev publishes no image of it, so even a chart with every
// optional service on renders no workload, Service or account for it.
func TestPersonalauthRendersNowhere(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes:    1,
			EchoNodes:      1,
			MessagingNodes: 1,
			MailboxNodes:   1,
			BlobstoreNodes: 2,
		},
		OptionalServices: &protoOperator.OptionalServices{Echo: true, Messaging: true, Mailbox: true, Blobstore: true},
	})
	for path := range charts.Files {
		if strings.Contains(path, "personalauth") {
			t.Errorf("personalauth rendered in %s", path)
		}
	}
}

// TestLlmCredentialServiceConfigsArePackagedAsSecrets guards the generalized
// version of the plaintext-credential exposure: pkg/bootstrap/deploy.go injects
// the real llm_credential value into the bootstrap config of every service named
// in llm_credential_services, but ConfigHasKeyMaterial used to be hardcoded on
// kernel/kmaker/gateway only — so any app service opted into that list had its
// credential rendered into a plain ConfigMap by construction. The list is
// config-driven, so this cannot be fixed by naming more services.
func TestLlmCredentialServiceConfigsArePackagedAsSecrets(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace:             "schematic",
		LlmCredentialServices: []string{"tasks"},
		Topology: &protoOperator.Topology{
			KernelNodes: 1,
			AppServices: map[string]int32{"tasks": 1, "widgeter": 1},
		},
	})

	// tasks holds the credential: Secret, never a ConfigMap.
	if _, ok := charts.Files["templates/tasks/configmap-0.yaml"]; ok {
		t.Error("tasks config is emitted as a ConfigMap; it holds the llm_credential value")
	}
	secret := chartFile(t, charts, "templates/tasks/secret-0.yaml")
	for _, want := range []string{"kind: Secret", "type: Opaque", "stringData:", "config.yaml:"} {
		if !strings.Contains(secret, want) {
			t.Errorf("tasks secret-0 missing %q\n--- secret ---\n%s", want, secret)
		}
	}
	tasksDep := chartFile(t, charts, "templates/tasks/deployment.yaml")
	if !strings.Contains(tasksDep, "- name: config\n        secret:\n          secretName: tasks0-config") {
		t.Errorf("tasks Deployment does not mount its config from a Secret\n--- deployment ---\n%s", tasksDep)
	}
	if strings.Contains(tasksDep, "configMap:\n          name: tasks0-config") {
		t.Errorf("tasks Deployment still mounts its config from a ConfigMap\n--- deployment ---\n%s", tasksDep)
	}

	// widgeter is not in the list: unchanged, still a plain ConfigMap.
	if _, ok := charts.Files["templates/widgeter/secret-0.yaml"]; ok {
		t.Error("widgeter config became a Secret; it carries no key material")
	}
	widgeterCM := chartFile(t, charts, "templates/widgeter/configmap-0.yaml")
	if !strings.Contains(widgeterCM, "kind: ConfigMap") {
		t.Errorf("widgeter config should still be a ConfigMap\n--- configmap ---\n%s", widgeterCM)
	}
	widgeterDep := chartFile(t, charts, "templates/widgeter/deployment.yaml")
	if !strings.Contains(widgeterDep, "configMap:\n          name: widgeter0-config") {
		t.Errorf("widgeter Deployment no longer mounts its config from a ConfigMap\n--- deployment ---\n%s", widgeterDep)
	}
}

// A tenant-owned service in llm_credential_services gets one config per tenant
// instance, and deploy.go injects the credential into every one of them.
func TestLlmCredentialTenantOwnedServiceConfigsArePackagedAsSecrets(t *testing.T) {
	charts := generateTestChartWithTenantOwned(t, &protoOperator.Config{
		Namespace:             "schematic",
		LlmCredentialServices: []string{"tasks"},
		Tenants:               []string{"acme", "globex"},
		Topology: &protoOperator.Topology{
			KernelNodes: 1,
			AppServices: map[string]int32{"tasks": 1},
		},
	}, map[string]bool{"tasks": true})

	for _, tenant := range []string{"acme", "globex"} {
		inst := TenantInstanceName("tasks", tenant)
		if _, ok := charts.Files[fmt.Sprintf("templates/%s/configmap-0.yaml", inst)]; ok {
			t.Errorf("%s config is emitted as a ConfigMap; it holds the llm_credential value", inst)
		}
		secret := chartFile(t, charts, fmt.Sprintf("templates/%s/secret-0.yaml", inst))
		if !strings.Contains(secret, "kind: Secret") {
			t.Errorf("%s secret-0 is not a Secret\n--- secret ---\n%s", inst, secret)
		}
	}
}

// TestEventbusGetsALongerLivenessBudget guards the k8s half of the 2026-09-13
// eventbus crash loop.
//
// eventbus embeds its Kafka broker in its own JVM, so restarting the pod also
// restarts the broker: every downstream Subscribe RPC reconnects at once (~25
// sessions inside one second on the live fleet) and the consumer groups
// rebalance. eventbus's health check probes Kafka, so it answers NOT_SERVING
// for as long as that takes — measured at 87-135s.
//
// The shared helper allows periodSeconds 10 x failureThreshold 3 = 30s, so the
// kubelet killed eventbus mid-rebalance on every restart, and each kill made
// the next rebalance dirtier: 7 restarts into CrashLoopBackOff. A post-restart
// rebalance is functionally a second cold start and needs a cold-start budget.
//
// eventbus's own UNHEALTHY_STREAK_THRESHOLD reports UNHEALTHY at ~240s, so the
// pod is normally restarted by its own verdict and this probe is the backstop —
// which is why this budget must stay LONGER than that 240s.
func TestEventbusGetsALongerLivenessBudget(t *testing.T) {
	src, err := os.ReadFile("generator.go")
	if err != nil {
		t.Fatalf("read generator.go: %v", err)
	}
	body := string(src)

	if !strings.Contains(body, `{{- define "schematic.grpcProbeEventbus" -}}`) {
		t.Fatal("the schematic.grpcProbeEventbus helper is missing")
	}
	if !strings.Contains(body, `if svc.Name == "eventbus" {`) ||
		!strings.Contains(body, `probeHelper = "schematic.grpcProbeEventbus"`) {
		t.Error("eventbus must select schematic.grpcProbeEventbus as its probe helper")
	}

	// Pull the helper body out and check the budget it actually encodes.
	i := strings.Index(body, `{{- define "schematic.grpcProbeEventbus" -}}`)
	j := strings.Index(body[i:], "{{- end }}")
	if j < 0 {
		t.Fatal("schematic.grpcProbeEventbus is not terminated")
	}
	helper := body[i : i+j]

	if !strings.Contains(helper, "grpc:\n  port: 8444") {
		t.Error("the eventbus probe must query grpc.health.v1 on the plaintext port 8444")
	}
	if strings.Contains(helper, "tcpSocket") {
		t.Error("a TCP accept stays true while eventbus's guts are dead")
	}
	if !strings.Contains(helper, "timeoutSeconds: 5") {
		t.Error("the eventbus probe needs timeoutSeconds above the 1s default, or the JVM flaps")
	}

	period := probeFieldSeconds(t, helper, "periodSeconds")
	threshold := probeFieldSeconds(t, helper, "failureThreshold")
	budget := period * threshold

	// Must clear the worst rebalance actually measured (135786ms), with margin.
	if budget < 270 {
		t.Errorf("eventbus liveness budget is %ds (period %d x threshold %d); needs >= 270s to "+
			"clear the observed 136s rebalance with margin", budget, period, threshold)
	}
	// Must stay behind eventbus's own 240s UNHEALTHY_STREAK_THRESHOLD so the
	// service's own verdict is what restarts it and this stays the backstop.
	if budget <= 240 {
		t.Errorf("eventbus liveness budget is %ds, which trips at or before eventbus's own "+
			"240s health verdict; the kubelet must be the backstop, not the trigger", budget)
	}
}

// probeFieldSeconds reads an integer "<field>: N" out of a rendered probe helper.
func probeFieldSeconds(t *testing.T, helper, field string) int {
	t.Helper()
	for _, line := range strings.Split(helper, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, field+":") {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(strings.TrimPrefix(line, field+":")), "%d", &n); err != nil {
			t.Fatalf("parse %s from %q: %v", field, line, err)
		}
		return n
	}
	t.Fatalf("probe helper does not set %s:\n%s", field, helper)
	return 0
}

// TestLivenessDoesNotDependOnDependencies guards defect #13. tacplus gates the
// grpc.health.v1 "" status on the service's required s2s channels, so a liveness
// probe on it fails whenever a dependency is down: on the 10-17 kernel roll every
// service went NOT_SERVING and the kubelet restarted all 17 healthy app pods.
// Liveness must be the process-alive tcpSocket helper; readiness keeps the
// dependency-gated gRPC check. eventbus alone keeps its 300s gRPC backstop.
func TestLivenessDoesNotDependOnDependencies(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes:   1,
			EventbusNodes: 1,
			AppServices:   map[string]int32{"widgeter": 1},
		},
	})
	helpers := chartFile(t, charts, "templates/_helpers.tpl")

	liveness := probeHelperBody(t, helpers, "schematic.livenessProbe")
	if !strings.Contains(liveness, "tcpSocket:\n  port: 8444") {
		t.Errorf("schematic.livenessProbe must be tcpSocket on the plaintext health port 8444:\n%s", liveness)
	}
	if strings.Contains(liveness, "grpc:") {
		t.Errorf("schematic.livenessProbe must not query the dependency-gated gRPC health status:\n%s", liveness)
	}
	for field, want := range map[string]int{"initialDelaySeconds": 10, "periodSeconds": 10, "timeoutSeconds": 5, "failureThreshold": 3} {
		if got := probeFieldSeconds(t, liveness, field); got != want {
			t.Errorf("schematic.livenessProbe %s = %d, want %d", field, got, want)
		}
	}

	for _, tc := range []struct{ path, liveness string }{
		{"templates/widgeter/deployment.yaml", "schematic.livenessProbe"},
		{"templates/stratum-people/statefulset.yaml", "schematic.livenessProbe"},
		{"templates/kernel/statefulset.yaml", "schematic.livenessProbe"},
		{"templates/eventbus/deployment.yaml", "schematic.grpcProbeEventbus"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			workload := chartFile(t, charts, tc.path)
			live := probeInclude(t, workload, "livenessProbe")
			ready := probeInclude(t, workload, "readinessProbe")
			if live != tc.liveness {
				t.Errorf("livenessProbe includes %q, want %q", live, tc.liveness)
			}
			if !strings.Contains(probeHelperBody(t, helpers, ready), "grpc:\n  port: 8444") {
				t.Errorf("readinessProbe helper %q must stay a gRPC check on port 8444", ready)
			}
			if tc.liveness == "schematic.livenessProbe" && live == ready {
				t.Errorf("livenessProbe and readinessProbe both include %q", live)
			}
		})
	}
}

// probeInclude returns the helper a workload's probe block includes.
func probeInclude(t *testing.T, workload, probe string) string {
	t.Helper()
	i := strings.Index(workload, "        "+probe+":\n")
	if i < 0 {
		t.Fatalf("workload has no %s:\n%s", probe, workload)
	}
	rest := workload[i:]
	j := strings.Index(rest, `include "`)
	if j < 0 {
		t.Fatalf("%s includes no helper:\n%s", probe, rest)
	}
	rest = rest[j+len(`include "`):]
	return rest[:strings.Index(rest, `"`)]
}

// probeHelperBody returns the body of a named helper in _helpers.tpl.
func probeHelperBody(t *testing.T, helpers, name string) string {
	t.Helper()
	def := `{{- define "` + name + `" -}}`
	i := strings.Index(helpers, def)
	if i < 0 {
		t.Fatalf("_helpers.tpl does not define %s", name)
	}
	j := strings.Index(helpers[i:], "{{- end }}")
	if j < 0 {
		t.Fatalf("%s is not terminated", name)
	}
	return helpers[i : i+j]
}

// TestGatewayServiceIsTheNEGBackend: the gateway's public entry is the cloud's
// TCP proxy load balancer, whose backend is a standalone NEG named by
// tacplus-dev/cloud (README, The public entry; tacplus-dev/roadmap
// decisions/network-exposure-2026-11-03.md, addendum "we terminate TLS, not
// the cloud"). So the gateway has ONE Service across its replicas, a
// ClusterIP carrying the NEG annotation with the agreed name
// <deployment>-gateway on port 443, its targetPort the gateway's TLS port:
// scaling the gateway never changes the cloud's backends.
func TestGatewayServiceIsTheNEGBackend(t *testing.T) {
	charts := generateDeployment(t, deploymentConfig("seatrials")) // two gateway replicas

	edge := chartFile(t, charts, "templates/gateway/service-edge.yaml")
	for _, want := range []string{
		"  name: gateway-edge\n",
		`    cloud.google.com/neg: '{"exposed_ports": {"443": {"name": "seatrials-gateway"}}}'` + "\n",
		"  type: ClusterIP\n",
		"  selector:\n    " + EdgePodLabel + ": gateway\n",
		"  - name: https\n    port: 443\n    targetPort: 8443\n",
	} {
		if !strings.Contains(edge, want) {
			t.Errorf("gateway's Service lacks %q:\n%s", want, edge)
		}
	}

	// One Service for every replica, and every replica behind it.
	objs := renderedObjects(t, charts)
	findObject(t, objs, "Service", "tac-seatrials", "gateway-edge")
	var negs []string
	for _, o := range objs {
		if o.Kind == "Service" && strings.Contains(o.Doc, "cloud.google.com/neg") {
			negs = append(negs, o.key())
		}
	}
	if len(negs) != 1 {
		t.Errorf("want exactly one NEG Service, got %v", negs)
	}
	deploys := chartFile(t, charts, "templates/gateway/deployment.yaml")
	if got := strings.Count(deploys, "        "+EdgePodLabel+": gateway\n"); got != 2 {
		t.Errorf("%d of the 2 gateway pods carry %s: gateway:\n%s", got, EdgePodLabel, deploys)
	}
}

// TestGatewayNEGInTheOneNamespaceLayout: without a deployment the namespace is
// the one name the chart has, so it names the NEG, unique per zone and project
// as a deployment's would be. The port is the configured one.
func TestGatewayNEGInTheOneNamespaceLayout(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Fqdn:      "cavalier.localtest.me",
		Port:      8443,
		Topology: &protoOperator.Topology{
			KernelNodes:  1,
			GatewayNodes: 1,
		},
	})

	edge := chartFile(t, charts, "templates/gateway/service-edge.yaml")
	for _, want := range []string{
		`    cloud.google.com/neg: '{"exposed_ports": {"8443": {"name": "schematic-gateway"}}}'` + "\n",
		"  type: ClusterIP\n",
		"  - name: https\n    port: 8443\n    targetPort: 8443\n",
	} {
		if !strings.Contains(edge, want) {
			t.Errorf("gateway's Service lacks %q:\n%s", want, edge)
		}
	}
}

// TestGenerateRendersNoLoadBalancer: only the cloud's proxy load balancer is
// public (decisions/network-exposure-2026-11-03.md). A Service of type
// LoadBalancer is a passthrough load balancer with a public IP of its own, so
// no layout renders one, nor a loadBalancerIP.
func TestGenerateRendersNoLoadBalancer(t *testing.T) {
	for name, charts := range map[string]*Charts{
		"deployment": generateDeployment(t, deploymentConfig("prod")),
		"one namespace": generateTestChart(t, &protoOperator.Config{
			Namespace: "schematic",
			Fqdn:      "console.example.net",
			Port:      443,
			Topology: &protoOperator.Topology{
				KernelNodes:    1,
				GatewayNodes:   1,
				EventbusNodes:  1,
				OpaNodes:       1,
				BlobstoreNodes: 2,
			},
			OptionalServices: &protoOperator.OptionalServices{Blobstore: true},
		}),
	} {
		for path, body := range charts.Files {
			if strings.Contains(string(body), "LoadBalancer") || strings.Contains(string(body), "loadBalancerIP") {
				t.Errorf("%s: %s renders a LoadBalancer:\n%s", name, path, body)
			}
		}
	}
}

// TestGenerateRendersNoLetsencrypt: the letsencrypt service retired with the
// in-deployment ACME path (decisions/certificates-by-pipeline-2026-11-03.md).
// The chart renders no letsencrypt workload, Service or config, no port 80 on
// the gateway's Service or pod.
func TestGenerateRendersNoLetsencrypt(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Fqdn:      "console.example.net",
		Port:      443,
		Topology: &protoOperator.Topology{
			KernelNodes:   1,
			GatewayNodes:  1,
			EventbusNodes: 1,
			OpaNodes:      1,
		},
	})

	for name, body := range charts.Files {
		if strings.Contains(strings.ToLower(name), "letsencrypt") || strings.Contains(strings.ToLower(name), "acme") {
			t.Errorf("chart renders %s", name)
		}
		if strings.Contains(strings.ToLower(string(body)), "letsencrypt") {
			t.Errorf("%s names letsencrypt:\n%s", name, body)
		}
	}

	gatewayEdge := chartFile(t, charts, "templates/gateway/service-edge.yaml")
	if strings.Contains(gatewayEdge, "port: 80\n") || strings.Contains(gatewayEdge, "name: http\n") {
		t.Errorf("gateway's Service renders a port 80:\n%s", gatewayEdge)
	}
	gatewayDeploy := chartFile(t, charts, "templates/gateway/deployment.yaml")
	if strings.Contains(gatewayDeploy, "name: http\n") || strings.Contains(gatewayDeploy, "name: acme\n") {
		t.Errorf("gateway Deployment declares an http or acme containerPort:\n%s", gatewayDeploy)
	}
}

// TestBlobstoreRendersAMirroredStatefulSetPair is the operator half of
// blob-store-2026-09-25.md: a 2-replica StatefulSet, a PVC per pod, both
// in-cluster ports published on the headless Service so the pods can dial each
// other by name, the peer list in the environment, and the config as a Secret.
//
// Each assertion is a way this service silently does not work. Rendered as
// Deployments the pods would have no stable name to mirror to; without the peer
// port on the HEADLESS Service `blobstore-1.blobstore:8081` would not resolve;
// without the PVC the blobs would live on an ephemeral filesystem and every write
// would still succeed.
func TestBlobstoreRendersAMirroredStatefulSetPair(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes:    1,
			BlobstoreNodes: 2,
		},
		OptionalServices: &protoOperator.OptionalServices{Blobstore: true},
	})

	ss := chartFile(t, charts, "templates/blobstore/statefulset.yaml")
	if !strings.Contains(ss, "kind: StatefulSet") {
		t.Fatalf("blobstore must be a StatefulSet:\n%s", ss)
	}
	if !strings.Contains(ss, "replicas: 2") {
		t.Errorf("blobstore must render 2 replicas — the mirror is a pair:\n%s", ss)
	}
	if !strings.Contains(ss, "volumeClaimTemplates") {
		t.Errorf("blobstore must own a volumeClaimTemplate; each pod holds its own copy of every blob:\n%s", ss)
	}
	for _, want := range []string{"name: bytes", "name: peer"} {
		if !strings.Contains(ss, want) {
			t.Errorf("the StatefulSet is missing container port %q:\n%s", want, ss)
		}
	}
	// The peer list names both pods at their stable per-pod DNS, this pod's own
	// included: the service picks itself out by hostname. It is blobstore's
	// Config.peers (BlobstorePeers, blobstore#10), not env (#17).
	if strings.Contains(ss, "BLOBSTORE_PEERS") {
		t.Errorf("the StatefulSet carries BLOBSTORE_PEERS; peers are blobstore's Config.peers:\n%s", ss)
	}
	peers := BlobstorePeers("schematic", 2)
	if want := []string{"blobstore-0.blobstore.schematic.svc.cluster.local:8081", "blobstore-1.blobstore.schematic.svc.cluster.local:8081"}; strings.Join(peers, ",") != strings.Join(want, ",") {
		t.Errorf("BlobstorePeers = %v, want %v", peers, want)
	}

	headless := chartFile(t, charts, "templates/blobstore/service-headless.yaml")
	if !strings.Contains(headless, "clusterIP: None") {
		t.Errorf("blobstore has no headless Service, so per-pod DNS would not exist:\n%s", headless)
	}
	for _, want := range []string{"name: peer", "port: 8081", "name: bytes", "port: 8080"} {
		if !strings.Contains(headless, want) {
			t.Errorf("the headless Service is missing %q — a peer could not reach that port:\n%s", want, headless)
		}
	}

	// The gateway reaches the bytes port through the per-replica ClusterIP Service.
	svc := chartFile(t, charts, "templates/blobstore/service-0.yaml")
	if !strings.Contains(svc, "name: bytes") || !strings.Contains(svc, "port: 8080") {
		t.Errorf("the per-replica Service does not publish the bytes port; the gateway could not proxy /b/:\n%s", svc)
	}

	// blobstore's config is a plain ConfigMap. It carries no key material: the
	// upload token is raw randomness verified by a record lookup, so there is no
	// signing key to package. It WAS a Secret when it carried token_hmac_key, and
	// that field no longer exists (decided 2026-09-27).
	cm := chartFile(t, charts, "templates/blobstore/configmap-0.yaml")
	if !strings.Contains(cm, "kind: ConfigMap") {
		t.Errorf("blobstore's config is not a ConfigMap:\n%s", cm)
	}
	if _, ok := charts.Files["templates/blobstore/secret-0.yaml"]; ok {
		t.Error("blobstore's config is still packaged as a Secret; it holds no key material")
	}
	// And no chart file names a signing key for it anywhere.
	for path, body := range charts.Files {
		if strings.Contains(string(body), "token_hmac_key") || strings.Contains(string(body), "tokenHmacKey") {
			t.Errorf("%s references an upload-token signing key; no such key exists", path)
		}
	}

	// Nothing is exposed outside the cluster: neither byte path has a
	// LoadBalancer, because the gateway owns the edge.
	for path, body := range charts.Files {
		if strings.Contains(path, "blobstore") && strings.Contains(string(body), "type: LoadBalancer") {
			t.Errorf("%s exposes blobstore outside the cluster; the gateway is the only route to it", path)
		}
	}
}

// TestBlobstoreRendersNothingWhenDisabled — it costs two PersistentVolumeClaims,
// so a cluster that has not asked for it must not get them.
func TestBlobstoreRendersNothingWhenDisabled(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes:    1,
			BlobstoreNodes: 2,
		},
	})
	for path := range charts.Files {
		if strings.Contains(path, "blobstore") {
			t.Errorf("blobstore rendered %s while optional_services.blobstore is false", path)
		}
	}
}

// A digest in image_digests pins that image to <repository>@<digest> in place
// of its tag; images with no entry keep the tag they had.
func TestImageDigestReplacesTagForPinnedImageOnly(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes: 1,
			OpaNodes:    1,
		},
		ImageDigests: map[string]string{"kernel": digest},
		LocalImages:  "localhost:5001",
	})

	values := chartFile(t, charts, "values.yaml")
	for _, want := range []string{
		"kernel:\n  image: localhost:5001/schematic/kernel@" + digest + "\n",
		"opa:\n  image: localhost:5001/schematic/opa:local\n",
	} {
		if !strings.Contains(values, want) {
			t.Errorf("values.yaml missing %q\n--- values.yaml ---\n%s", want, values)
		}
	}
}

// Two builds pushed under the same :local tag differ only in digest. With the
// digests pinned, the second build must change the pod template so the
// rollout happens on its own instead of by `rollout restart`.
func TestNewImageDigestChangesRenderedPodTemplate(t *testing.T) {
	kernelTemplate := func(digest string) string {
		cfg := &protoOperator.Config{
			Namespace:    "schematic",
			Topology:     &protoOperator.Topology{KernelNodes: 1},
			ImageDigests: map[string]string{"kernel": digest},
			LocalImages:  "us-central1-docker.pkg.dev/proj/fleet",
		}
		var st appsv1.StatefulSet
		decodeManifest(t, renderedManifests(t, generateTestChart(t, cfg)), "StatefulSet/kernel", &st)
		var image string
		for _, c := range st.Spec.Template.Spec.Containers {
			if c.Name == "kernel" {
				image = c.Image
			}
		}
		if want := "us-central1-docker.pkg.dev/proj/fleet/schematic/kernel@" + digest; image != want {
			t.Fatalf("kernel image = %q, want %q", image, want)
		}
		out, err := k8syaml.Marshal(st.Spec.Template)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}

	first := kernelTemplate("sha256:" + strings.Repeat("11", 32))
	second := kernelTemplate("sha256:" + strings.Repeat("22", 32))
	if first == second {
		t.Fatal("a new build's digest left kernel's pod template unchanged: the StatefulSet would not roll")
	}
}

// The coop runs pigeons as Jobs in a namespace of its own (A30 §3.3, §3.7):
// listing it in app_services renders that namespace with default-deny
// policies and a quota, and grants the coop's service account exactly the Job
// lifecycle there. No other app service gets any of it.
func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestFreshKernelInstallation(t *testing.T) {
	g := New("test", "1.2", nil, nil, nil)
	g = g.ForFreshFleet()
	cfg := &protoOperator.Config{Deployment: "prod", Topology: &protoOperator.Topology{KernelNodes: 1, GatewayNodes: 1}}
	charts, err := g.Generate(cfg, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Topology.KernelNodes = 3
	if _, err := g.Generate(cfg, 1, false); err == nil {
		t.Fatal("shared volume identity allowed for three kernels")
	}
	ss := chartFile(t, charts, "templates/kernel/statefulset.yaml")
	for _, w := range []string{"- name: installation\n          mountPath: /etc/tacplus/installation\n          readOnly: true", "- name: installation\n        configMap:\n          name: kernel-installation\n          items:\n          - key: marker.json\n            path: marker.json", "accessModes: [ReadWriteOncePod]"} {
		if !strings.Contains(ss, w) {
			t.Errorf("missing %s", w)
		}
	}
	for name, body := range charts.Files {
		if name != "templates/kernel/statefulset.yaml" && strings.Contains(string(body), "kernel-installation") {
			t.Errorf("installer-owned marker leaked into %s", name)
		}
	}
}

func TestFreshFleetHasNoTenantOwnership(t *testing.T) {
	cfg := &protoOperator.Config{Deployment: "prod", Topology: &protoOperator.Topology{KernelNodes: 1, GatewayNodes: 1}}
	g := New("3-0", "3.0", nil, nil, nil)
	g.installationMarker = true
	ch, err := g.Generate(cfg, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	for file := range ch.Files {
		if strings.Contains(file, "stratum-") {
			t.Errorf("tenant template %s in fresh release", file)
		}
	}
	if !strings.Contains(chartFile(t, ch, "Chart.yaml"), "tacplus.dev/ownership: fleet-v1") {
		t.Error("no release ownership")
	}
	cfg.Tenants = []string{"acme"}
	cfg.TenantIds = map[string]string{"acme": "a1b2c3d4"}
	if _, err = g.Generate(cfg, 1, false); err == nil {
		t.Fatal("accepted tenant inventory in fleet chart")
	}
}
