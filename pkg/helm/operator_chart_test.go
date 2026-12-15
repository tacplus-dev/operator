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

	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
)

// The operator's own chart (helm/) gives the operator exactly one input, the
// uni-config Secret the deployment's pipeline applies (#17): no ConfigMap or
// Secret of config rendered from helm values, no config bundle unpacked, no
// env at all (its kernel token is named in its chassis bootstrap's
// k8s_token_file, #75), no service-link variables.
func TestOperatorChartReadsOnlyTheUniConfigSecret(t *testing.T) {
	for _, vals := range []map[string]interface{}{
		{},
		{"operator": map[string]interface{}{"deployment": "prod"}},
	} {
		objs, dep := renderOperatorChart(t, vals)
		for _, obj := range objs {
			if obj.Kind == "ConfigMap" || obj.Kind == "Secret" {
				t.Errorf("the chart renders %s/%s: the operator's config and secrets come only from the uni-config Secret", obj.Kind, obj.Name)
			}
		}
		pod := dep.Spec.Template.Spec
		if pod.EnableServiceLinks == nil || *pod.EnableServiceLinks {
			t.Error("the operator pod does not set enableServiceLinks: false")
		}
		if len(pod.InitContainers) != 0 {
			t.Errorf("the operator pod has init containers %v; nothing is unpacked into it", pod.InitContainers)
		}
		var uniConfigVolume string
		for _, v := range pod.Volumes {
			switch {
			case v.Secret != nil && v.Secret.SecretName == "uni-config":
				uniConfigVolume = v.Name
			case v.Secret != nil:
				t.Errorf("volume %s mounts Secret %s; the uni-config is the only one", v.Name, v.Secret.SecretName)
			case v.ConfigMap != nil:
				t.Errorf("volume %s mounts ConfigMap %s; the uni-config is the operator's only input", v.Name, v.ConfigMap.Name)
			}
		}
		if uniConfigVolume == "" {
			t.Fatalf("the operator pod does not mount the uni-config Secret: %+v", pod.Volumes)
		}
		if len(pod.Containers) != 1 {
			t.Fatalf("operator pod has %d containers, want 1", len(pod.Containers))
		}
		c := pod.Containers[0]
		var mountPath string
		for _, m := range c.VolumeMounts {
			if m.Name == uniConfigVolume {
				mountPath = m.MountPath
			}
		}
		if want := "--uni-config=" + mountPath + "/uni-config"; mountPath == "" || !slices.Contains(c.Args, want) {
			t.Errorf("operator args %v do not read the mounted uni-config (%s)", c.Args, want)
		}
		for _, e := range c.Env {
			t.Errorf("the operator pod sets env %s; configuration comes only from the uni-config", e.Name)
		}
		for _, e := range c.EnvFrom {
			t.Errorf("the operator pod takes env from %+v; configuration comes only from the uni-config", e)
		}
	}
}

func renderOperatorManifest(t *testing.T, vals map[string]interface{}) string {
	t.Helper()
	manifest, err := tryOperatorManifest(t, vals)
	if err != nil {
		t.Fatalf("helm dry-run render: %v", err)
	}
	return manifest
}

func tryOperatorManifest(t *testing.T, vals map[string]interface{}) (string, error) {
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
		return "", err
	}
	return rel.Manifest, nil
}

// renderOperatorChart renders the operator's own chart with vals and returns
// its objects' kind, name and namespace, and its Deployment.
func renderOperatorChart(t *testing.T, vals map[string]interface{}) ([]metav1.PartialObjectMetadata, appsv1.Deployment) {
	t.Helper()
	manifest := renderOperatorManifest(t, vals)
	var objs []metav1.PartialObjectMetadata
	var dep appsv1.Deployment
	for _, doc := range releaseutil.SplitManifests(manifest) {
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
	if want := []string{"Deployment", "ServiceAccount"}; !slices.Equal(operatorChartKinds(objs), want) {
		t.Errorf("deployment render kinds = %v, want %v", operatorChartKinds(objs), want)
	}
	if got := dep.Spec.Template.Spec.ServiceAccountName; got != "operator" {
		t.Errorf("Deployment runs as %q, want operator", got)
	}

	objs, dep = renderOperatorChart(t, map[string]interface{}{})
	if want := []string{"ClusterRole", "ClusterRoleBinding", "Deployment", "Namespace", "Role", "RoleBinding", "ServiceAccount"}; !slices.Equal(operatorChartKinds(objs), want) {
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
// filesystem. Everything the operator writes is a volume: /config (the
// uni-config expanded, into a child it creates there) and /tmp (os.MkdirTemp,
// the helm SDK's homes, --home).
func TestOperatorChartHardensThePod(t *testing.T) {
	for _, tc := range []struct {
		name string
		vals map[string]interface{}
	}{
		{"default", map[string]interface{}{}},
		{"deployment", map[string]interface{}{"operator": map[string]interface{}{"deployment": "prod"}}},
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
			// --dir is a directory the operator creates inside the /config
			// volume, never the volume's root: root owns an emptyDir's root, and
			// the operator chmods the directory it expands into, which only an
			// owner may.
			var dir string
			for _, arg := range op.Args {
				if v, ok := strings.CutPrefix(arg, "--dir="); ok {
					dir = v
				}
			}
			if child, ok := strings.CutPrefix(dir, "/config/"); !ok || child == "" || strings.Contains(child, "/") {
				t.Errorf("operator container: --dir=%s is not a directory directly under the /config volume", dir)
			}
			if !slices.Contains(op.Args, "--home=/tmp") {
				t.Errorf("operator container: args %v do not keep its homes under /tmp (--home=/tmp)", op.Args)
			}
		})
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

// Helm records supplied values even when the chart never renders them.
func TestOperatorChartRejectsLegacyValues(t *testing.T) {
	for _, vals := range []map[string]interface{}{
		{"config": map[string]interface{}{"crypto": "synthetic-crypto"}},
		{"config": map[string]interface{}{"settings": "deployment: seatrials"}},
		{"operator": map[string]interface{}{"localImages": "registry.example/fleet"}},
	} {
		_, err := tryOperatorManifest(t, vals)
		if err == nil || !strings.Contains(err.Error(), "uni-config Secret") || strings.Contains(err.Error(), "synthetic-crypto") {
			t.Errorf("expected a safe refusal naming the uni-config Secret, got %v", err)
		}
	}
}

func TestOperatorChartFleetRender(t *testing.T) {
	got := renderOperatorManifest(t, map[string]interface{}{
		"operator": map[string]interface{}{
			"deployment": "seatrials", "image": "img", "imagePullSecret": "",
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

func TestOperatorChartProjectsNamespaceAndKernelAudience(t *testing.T) {
	_, dep := renderOperatorChart(t, map[string]interface{}{
		"operator": map[string]interface{}{"deployment": "seatrials"},
	})
	pod := dep.Spec.Template.Spec
	volume, file, ok := mountedFile(pod.Containers[0].VolumeMounts, "/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if !ok {
		t.Fatal("operator namespace file is not mounted")
	}
	var namespace, audience bool
	for _, v := range pod.Volumes {
		if v.Projected == nil {
			continue
		}
		for _, s := range v.Projected.Sources {
			if v.Name == volume && s.DownwardAPI != nil {
				for _, item := range s.DownwardAPI.Items {
					if item.Path == file && item.FieldRef != nil && item.FieldRef.FieldPath == "metadata.namespace" {
						namespace = true
					}
				}
			}
			if v.Name == "kernel-token" && s.ServiceAccountToken != nil {
				audience = s.ServiceAccountToken.Audience == protoKernel.DefaultK8sServiceAccountAudience
			}
		}
	}
	if !namespace || !audience {
		t.Fatalf("operator projections: namespace=%t, kernel audience matches=%t", namespace, audience)
	}
}
