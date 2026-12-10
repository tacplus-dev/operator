package helm

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/action"
	helmloader "helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/releaseutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8syaml "sigs.k8s.io/yaml"
)

// The operator's own chart (helm/) must deliver images.yaml to the in-cluster
// operator. LoadConfig merges image_digests from <config dir>/images.yaml, but a
// chart that never puts the file there leaves every image on its mutable tag,
// and a new build pushed under :local rolls nothing. A changed manifest must
// also roll the operator itself, or it keeps reconciling the old digests.
func TestOperatorChartDeliversImagesYAML(t *testing.T) {
	ch, err := helmloader.Load("../../helm")
	if err != nil {
		t.Fatalf("loading operator chart: %v", err)
	}
	render := func(images string) (corev1.ConfigMap, appsv1.Deployment) {
		install := action.NewInstall(new(action.Configuration))
		install.ReleaseName = "schematic-operator"
		install.Namespace = "schematic"
		install.DryRun = true
		install.ClientOnly = true
		rel, err := install.Run(ch, map[string]interface{}{
			"config": map[string]interface{}{
				"settings": "namespace: schematic\n",
				"crypto":   "pki: {}\n",
				"bundle":   "c2VydmljZXMK",
				"images":   images,
			},
		})
		if err != nil {
			t.Fatalf("helm dry-run render: %v", err)
		}
		var cm corev1.ConfigMap
		var dep appsv1.Deployment
		for _, doc := range releaseutil.SplitManifests(rel.Manifest) {
			switch {
			case strings.Contains(doc, "kind: ConfigMap") && strings.Contains(doc, "name: schematic-operator-config"):
				if err := k8syaml.Unmarshal([]byte(doc), &cm); err != nil {
					t.Fatal(err)
				}
			case strings.Contains(doc, "kind: Deployment"):
				if err := k8syaml.Unmarshal([]byte(doc), &dep); err != nil {
					t.Fatal(err)
				}
			}
		}
		return cm, dep
	}

	first := "image_digests:\n  kernel: sha256:" + strings.Repeat("11", 32) + "\n"
	second := "image_digests:\n  kernel: sha256:" + strings.Repeat("22", 32) + "\n"
	cm, dep := render(first)

	if got := cm.Data["images.yaml"]; got != first {
		t.Errorf("schematic-operator-config images.yaml = %q, want %q", got, first)
	}
	var mounted bool
	for _, c := range dep.Spec.Template.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if m.Name == "config" && m.MountPath == "/config/images.yaml" && m.SubPath == "images.yaml" {
				mounted = true
			}
		}
	}
	if !mounted {
		t.Errorf("operator container does not mount images.yaml at /config/images.yaml: %+v", dep.Spec.Template.Spec.Containers[0].VolumeMounts)
	}

	_, depSecond := render(second)
	if dep.Spec.Template.Annotations["checksum/config-images"] == depSecond.Spec.Template.Annotations["checksum/config-images"] {
		t.Error("a new images.yaml left the operator pod template unchanged: the operator keeps deploying the old digests")
	}
}

func renderOperatorManifest(t *testing.T, vals map[string]interface{}) string {
	t.Helper()
	ch, err := helmloader.Load("../../helm")
	if err != nil {
		t.Fatalf("loading operator chart: %v", err)
	}
	install := action.NewInstall(new(action.Configuration))
	install.ReleaseName = "schematic-operator"
	install.Namespace = "schematic"
	install.DryRun = true
	install.ClientOnly = true
	rel, err := install.Run(ch, vals)
	if err != nil {
		t.Fatalf("helm dry-run render: %v", err)
	}
	return rel.Manifest
}

// renderOperatorChart renders the operator's own chart with vals and returns
// its objects' kind, name and namespace, and its Deployment.
func renderOperatorChart(t *testing.T, vals map[string]interface{}) ([]metav1.PartialObjectMetadata, appsv1.Deployment) {
	t.Helper()
	var objs []metav1.PartialObjectMetadata
	var dep appsv1.Deployment
	for _, doc := range releaseutil.SplitManifests(renderOperatorManifest(t, vals)) {
		var obj metav1.PartialObjectMetadata
		if err := k8syaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatal(err)
		}
		if obj.Kind == "" {
			continue
		}
		objs = append(objs, obj)
		if obj.Kind == "Deployment" {
			if err := k8syaml.Unmarshal([]byte(doc), &dep); err != nil {
				t.Fatal(err)
			}
		}
	}
	return objs, dep
}

func operatorChartKinds(objs []metav1.PartialObjectMetadata) []string {
	var kinds []string
	for _, obj := range objs {
		if !slices.Contains(kinds, obj.Kind) {
			kinds = append(kinds, obj.Kind)
		}
	}
	slices.Sort(kinds)
	return kinds
}

// TestOperatorChartForADeployment: with operator.deployment set the operator
// runs in tac-<deployment> as the ServiceAccount operator, which
// deploymentproxy's Role binds by name, and the chart holds nothing the
// pipelines own: no Namespace, nothing cluster-scoped, no Role or RoleBinding.
// Without it the chart renders what it always has.
func TestOperatorChartForADeployment(t *testing.T) {
	objs, dep := renderOperatorChart(t, map[string]interface{}{
		"operator": map[string]interface{}{"deployment": "prod", "managedNamespaces": []interface{}{"other"}},
	})
	for _, obj := range objs {
		if obj.Namespace != "tac-prod" {
			t.Errorf("%s %s in namespace %q, want tac-prod", obj.Kind, obj.Name, obj.Namespace)
		}
		switch obj.Kind {
		case "Namespace", "ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding":
			t.Errorf("chart renders %s %s for a deployment", obj.Kind, obj.Name)
		case "ServiceAccount":
			if obj.Name != "operator" {
				t.Errorf("ServiceAccount is %s, want operator", obj.Name)
			}
		}
	}
	if want := []string{"ConfigMap", "Deployment", "Secret", "ServiceAccount"}; !slices.Equal(operatorChartKinds(objs), want) {
		t.Errorf("deployment render kinds = %v, want %v", operatorChartKinds(objs), want)
	}
	if got := dep.Spec.Template.Spec.ServiceAccountName; got != "operator" {
		t.Errorf("Deployment runs as %q, want operator", got)
	}

	objs, dep = renderOperatorChart(t, map[string]interface{}{})
	if want := []string{"ClusterRole", "ClusterRoleBinding", "ConfigMap", "Deployment", "Namespace", "Role", "RoleBinding", "Secret", "ServiceAccount"}; !slices.Equal(operatorChartKinds(objs), want) {
		t.Errorf("default render kinds = %v, want %v", operatorChartKinds(objs), want)
	}
	for _, obj := range objs {
		if obj.Namespace != "" && obj.Namespace != "schematic" {
			t.Errorf("default render: %s %s in namespace %q, want schematic", obj.Kind, obj.Name, obj.Namespace)
		}
	}
	if got := dep.Spec.Template.Spec.ServiceAccountName; got != "schematic-operator" {
		t.Errorf("default render: Deployment runs as %q, want schematic-operator", got)
	}
}

// TestOperatorChartHardensThePod (#39): the operator's pod runs as the release
// image's non-root user with the runtime's seccomp profile, and each of its
// containers cannot escalate, holds no capability and has a read-only root
// filesystem. Everything the operator writes is a volume: /config (its config
// directory, in either layout) and /tmp (os.MkdirTemp, the helm SDK's homes).
func TestOperatorChartHardensThePod(t *testing.T) {
	bundle := map[string]interface{}{"bundle": "c2VydmljZXMK"}
	for _, tc := range []struct {
		name string
		vals map[string]interface{}
		init bool
	}{
		{"default", map[string]interface{}{}, false},
		{"bundle", map[string]interface{}{"config": bundle}, true},
		{"deployment", map[string]interface{}{"operator": map[string]interface{}{"deployment": "prod"}}, false},
		{"deployment and bundle", map[string]interface{}{"operator": map[string]interface{}{"deployment": "prod"}, "config": bundle}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, dep := renderOperatorChart(t, tc.vals)
			pod := dep.Spec.Template.Spec
			psc := pod.SecurityContext
			if psc == nil {
				t.Fatal("pod has no securityContext")
			}
			if psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot {
				t.Error("pod securityContext: runAsNonRoot is not true")
			}
			for field, got := range map[string]*int64{"runAsUser": psc.RunAsUser, "runAsGroup": psc.RunAsGroup, "fsGroup": psc.FSGroup} {
				if got == nil || *got != 65532 {
					t.Errorf("pod securityContext: %s = %v, want 65532", field, got)
				}
			}
			if psc.SeccompProfile == nil || psc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
				t.Errorf("pod securityContext: seccompProfile = %+v, want RuntimeDefault", psc.SeccompProfile)
			}

			containers := append(slices.Clone(pod.InitContainers), pod.Containers...)
			if got := len(pod.InitContainers) == 1; got != tc.init {
				t.Errorf("init containers = %d, want the extract-config one: %v", len(pod.InitContainers), tc.init)
			}
			for _, c := range containers {
				sc := c.SecurityContext
				if sc == nil {
					t.Errorf("container %s has no securityContext", c.Name)
					continue
				}
				if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
					t.Errorf("container %s: allowPrivilegeEscalation is not false", c.Name)
				}
				if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
					t.Errorf("container %s: readOnlyRootFilesystem is not true", c.Name)
				}
				if sc.Capabilities == nil || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) || len(sc.Capabilities.Add) != 0 {
					t.Errorf("container %s: capabilities = %+v, want drop [ALL] and no add", c.Name, sc.Capabilities)
				}
			}

			emptyDirs := map[string]bool{}
			for _, v := range pod.Volumes {
				if v.EmptyDir != nil {
					emptyDirs[v.Name] = true
				}
			}
			var op corev1.Container
			for _, c := range pod.Containers {
				if c.Name == "schematic-operator" {
					op = c
				}
			}
			mounts := map[string]corev1.VolumeMount{}
			for _, m := range op.VolumeMounts {
				mounts[m.MountPath] = m
			}
			// /etc/tacplus: the operator writes its own chassis bootstrap at
			// tacplus 2.8's fixed path, /etc/tacplus/bootstrap.yaml (#75).
			for _, path := range []string{"/config", "/tmp", "/etc/tacplus"} {
				m, ok := mounts[path]
				if !ok || !emptyDirs[m.Name] || m.SubPath != "" || m.ReadOnly {
					t.Errorf("operator container: %s is not a writable emptyDir mount: %+v", path, m)
				}
			}
			env := map[string]string{}
			for _, e := range op.Env {
				env[e.Name] = e.Value
			}
			for _, name := range []string{"HOME", "HELM_CACHE_HOME", "HELM_CONFIG_HOME", "HELM_DATA_HOME"} {
				if !strings.HasPrefix(env[name], "/tmp") {
					t.Errorf("operator container: %s = %q, want a path under /tmp", name, env[name])
				}
			}
		})
	}
}

// TestOperatorChartPinsTheInitImage (#41, trivy KSV-0125): the extract-config
// init container runs a busybox image pinned by digest, not the mutable
// busybox:latest, so what extracts the operator's config bundle cannot change
// under the chart.
func TestOperatorChartPinsTheInitImage(t *testing.T) {
	_, dep := renderOperatorChart(t, map[string]interface{}{"config": map[string]interface{}{"bundle": "c2VydmljZXMK"}})
	if len(dep.Spec.Template.Spec.InitContainers) != 1 {
		t.Fatalf("init containers = %d, want the extract-config one", len(dep.Spec.Template.Spec.InitContainers))
	}
	image := dep.Spec.Template.Spec.InitContainers[0].Image
	name, digest, pinned := strings.Cut(image, "@sha256:")
	if !pinned || len(digest) != 64 {
		t.Errorf("extract-config image %q is not pinned by a sha256 digest", image)
	}
	if !strings.HasPrefix(name, "busybox:") || strings.HasSuffix(name, ":latest") {
		t.Errorf("extract-config image %q, want busybox at a release tag", image)
	}
}

// The operator reads its uni-config Secret by name, with get alone, and only in
// its own namespace (#17 step 4): no rule names it in a managed namespace.
func TestOperatorRoleReadsOnlyTheUniConfigSecretByName(t *testing.T) {
	manifest := renderOperatorManifest(t, map[string]interface{}{
		"operator": map[string]interface{}{
			"namespace": "schematic", "managedNamespaces": []interface{}{"other"},
		},
	})
	roles := map[string][]rbacv1.PolicyRule{}
	for _, doc := range releaseutil.SplitManifests(manifest) {
		var role rbacv1.Role
		if err := k8syaml.Unmarshal([]byte(doc), &role); err != nil {
			t.Fatal(err)
		}
		if role.Kind == "Role" {
			roles[role.Namespace] = role.Rules
		}
	}
	want := rbacv1.PolicyRule{
		APIGroups: []string{""}, Resources: []string{"secrets"},
		ResourceNames: []string{"uni-config"}, Verbs: []string{"get"},
	}
	registry := rbacv1.PolicyRule{
		APIGroups: []string{""}, Resources: []string{"secrets"},
		ResourceNames: []string{"gitlab-registry"}, Verbs: []string{"get"},
	}
	for _, ns := range []string{"schematic", "other"} {
		rules, ok := roles[ns]
		if !ok {
			t.Fatalf("missing Role in %s", ns)
		}
		var named []rbacv1.PolicyRule
		for _, rule := range rules {
			if rule.ResourceNames != nil {
				named = append(named, rule)
			}
		}
		if ns == "schematic" && !reflect.DeepEqual(named, []rbacv1.PolicyRule{want, registry}) {
			t.Errorf("%s Role rules with resourceNames = %+v, want [%+v %+v]", ns, named, want, registry)
		}
		if ns == "other" && len(named) != 0 {
			t.Errorf("%s Role has rules with resourceNames: %+v", ns, named)
		}
	}
}

// Collect Secret rules across all Roles in each namespace, checking cluster
// grants and wildcards before filtering down to those namespaced rules.
func operatorSecretRulesByNamespace(t *testing.T, manifest string) map[string][]rbacv1.PolicyRule {
	t.Helper()
	byNamespace := map[string][]rbacv1.PolicyRule{}
	for _, doc := range releaseutil.SplitManifests(manifest) {
		var role rbacv1.Role // ClusterRole has the same metadata and rules.
		if err := k8syaml.Unmarshal([]byte(doc), &role); err != nil {
			t.Fatal(err)
		}
		if role.Kind != "Role" && role.Kind != "ClusterRole" {
			continue
		}
		for _, rule := range role.Rules {
			for _, fields := range [][]string{rule.Verbs, rule.Resources, rule.APIGroups, rule.ResourceNames} {
				for _, field := range fields {
					if strings.Contains(field, "*") {
						t.Errorf("%s %s/%s has wildcard in rule %+v", role.Kind, role.Namespace, role.Name, rule)
					}
				}
			}
			if !slices.Contains(rule.Resources, "secrets") {
				continue
			}
			if slices.Contains(rule.Verbs, "watch") {
				t.Errorf("%s %s/%s grants watch on Secrets", role.Kind, role.Namespace, role.Name)
			}
			if role.Kind == "ClusterRole" {
				t.Errorf("ClusterRole %s grants access to Secrets: %+v", role.Name, rule)
				continue
			}
			byNamespace[role.Namespace] = append(byNamespace[role.Namespace], rule)
		}
	}
	return byNamespace
}

func TestOperatorChartSecretRules(t *testing.T) {
	uniConfig := rbacv1.PolicyRule{
		APIGroups: []string{""}, Resources: []string{"secrets"},
		ResourceNames: []string{"uni-config"}, Verbs: []string{"get"},
	}
	registry := rbacv1.PolicyRule{
		APIGroups: []string{""}, Resources: []string{"secrets"},
		ResourceNames: []string{"gitlab-registry"}, Verbs: []string{"get"},
	}
	fleet := rbacv1.PolicyRule{
		APIGroups: []string{""}, Resources: []string{"secrets"},
		Verbs: []string{"get", "list", "create", "update", "patch", "delete"},
	}
	for _, tc := range []struct {
		name    string
		managed []interface{}
		want    map[string][]rbacv1.PolicyRule
	}{
		{"default", nil, map[string][]rbacv1.PolicyRule{"schematic": {uniConfig, registry, fleet}}},
		{"separate", []interface{}{"other"}, map[string][]rbacv1.PolicyRule{"schematic": {uniConfig, registry}, "other": {fleet}}},
		{"overlapping", []interface{}{"schematic", "other"}, map[string][]rbacv1.PolicyRule{"schematic": {uniConfig, registry, fleet}, "other": {fleet}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vals := map[string]interface{}{}
			if tc.managed != nil {
				vals["operator"] = map[string]interface{}{"namespace": "schematic", "managedNamespaces": tc.managed}
			}
			got := operatorSecretRulesByNamespace(t, renderOperatorManifest(t, vals))
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Secret rules = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// With the fleet's values (fleet-seatrials deploy/apply.sh: operator.deployment
// and every config.* set) the chart renders byte for byte what it rendered
// before the uni-config Secret was read (#17 step 4): the golden is that render.
func TestOperatorChartRenderUnchangedWithoutUniConfig(t *testing.T) {
	got := renderOperatorManifest(t, map[string]interface{}{
		"operator": map[string]interface{}{
			"deployment": "seatrials", "image": "img", "imagePullSecret": "", "localImages": "x",
		},
		"config": map[string]interface{}{
			"settings": "deployment: seatrials\n", "crypto": "pki: {}\n",
			"images": "image_digests: {}\n", "bundle": "c2VydmljZXMK",
		},
	})
	const golden = "testdata/operator-chart-fleet.golden.yaml"
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("fleet chart render differs from %s", golden)
	}
}
