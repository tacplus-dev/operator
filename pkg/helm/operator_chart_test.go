package helm

import (
	"slices"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/action"
	helmloader "helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/releaseutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8syaml "sigs.k8s.io/yaml"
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

// renderOperatorChart renders the operator's own chart with vals and returns
// its objects' kind, name and namespace, and its Deployment.
func renderOperatorChart(t *testing.T, vals map[string]interface{}) ([]metav1.PartialObjectMetadata, appsv1.Deployment) {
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
	var objs []metav1.PartialObjectMetadata
	var dep appsv1.Deployment
	for _, doc := range releaseutil.SplitManifests(rel.Manifest) {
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
// uni-config expanded) and /tmp (os.MkdirTemp, the helm SDK's homes, --home).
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
			if !slices.Contains(op.Args, "--home=/tmp") {
				t.Errorf("operator container: args %v do not keep its homes under /tmp", op.Args)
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
