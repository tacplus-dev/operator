package reconciler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"helm.sh/helm/v3/pkg/action"
	helmchart "helm.sh/helm/v3/pkg/chart"
	helmloader "helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	helmrelease "helm.sh/helm/v3/pkg/release"
	helmstorage "helm.sh/helm/v3/pkg/storage"
	helmdriver "helm.sh/helm/v3/pkg/storage/driver"
	helmtime "helm.sh/helm/v3/pkg/time"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/tacplus-dev/operator/pkg/helm"
	"github.com/tacplus-dev/operator/pkg/upgrade"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

func TestRemoveKernelHotfixDrift(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding apps scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding core scheme: %v", err)
	}

	st := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kernel",
			Namespace: "schematic",
			Labels: map[string]string{
				helm.ManagedByLabel: helm.ManagedByValue,
			},
		},
		Spec: appsv1.StatefulSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:    "kernel",
							Command: []string{"java"},
							Args:    []string{"-jar", "/hotfix/kernel-261.jar"},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "bootstrap", MountPath: "/bootstrap"},
								{Name: "data", MountPath: "/app/data"},
								{Name: "kernel-hotfix", MountPath: "/hotfix"},
							},
						},
					},
					Volumes: []corev1.Volume{
						{Name: "bootstrap", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "config-0", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}}},
						{Name: "kernel-hotfix", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/opt/schematic-hotfix"}}},
					},
				},
			},
		},
	}

	r := &Reconciler{
		client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(st).Build(),
		log:    zap.NewNop(),
	}

	if err := r.removeKernelHotfixDrift(context.Background(), "schematic"); err != nil {
		t.Fatalf("removing hotfix drift: %v", err)
	}

	var got appsv1.StatefulSet
	if err := r.client.Get(context.Background(), types.NamespacedName{Namespace: "schematic", Name: "kernel"}, &got); err != nil {
		t.Fatalf("getting statefulset: %v", err)
	}

	kernel := got.Spec.Template.Spec.Containers[0]
	if len(kernel.Command) != 0 {
		t.Fatalf("expected command to be cleared, got %#v", kernel.Command)
	}
	if len(kernel.Args) != 0 {
		t.Fatalf("expected args to be cleared, got %#v", kernel.Args)
	}
	if names := volumeMountNames(kernel.VolumeMounts); len(names) != 2 || names[0] != "bootstrap" || names[1] != "data" {
		t.Fatalf("unexpected volume mounts after cleanup: %#v", names)
	}
	if names := volumeNames(got.Spec.Template.Spec.Volumes); len(names) != 2 || names[0] != "bootstrap" || names[1] != "config-0" {
		t.Fatalf("unexpected volumes after cleanup: %#v", names)
	}
}

func TestRemoveKernelHotfixDriftSkipsNonHelmStatefulSet(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding apps scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding core scheme: %v", err)
	}

	st := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "kernel", Namespace: "schematic"},
		Spec: appsv1.StatefulSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "kernel",
						Command: []string{"java"},
						Args:    []string{"-jar", "/hotfix/kernel-261.jar"},
					}},
				},
			},
		},
	}

	r := &Reconciler{
		client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(st).Build(),
		log:    zap.NewNop(),
	}

	if err := r.removeKernelHotfixDrift(context.Background(), "schematic"); err != nil {
		t.Fatalf("removing hotfix drift: %v", err)
	}

	var got appsv1.StatefulSet
	if err := r.client.Get(context.Background(), types.NamespacedName{Namespace: "schematic", Name: "kernel"}, &got); err != nil {
		t.Fatalf("getting statefulset: %v", err)
	}
	if len(got.Spec.Template.Spec.Containers[0].Args) == 0 {
		t.Fatal("expected non-Helm StatefulSet to be left unchanged")
	}
}

func TestIsStalePendingRelease(t *testing.T) {
	now := time.Date(2026, 6, 17, 22, 0, 0, 0, time.UTC)

	rel := &helmrelease.Release{
		Info: &helmrelease.Info{
			Status:       helmrelease.StatusPendingUpgrade,
			LastDeployed: helmtime.Time{Time: now.Add(-StalePendingReleaseAge)},
		},
	}
	stale, age := isStalePendingRelease(rel, now)
	if !stale {
		t.Fatal("expected pending release at timeout to be stale")
	}
	if age != StalePendingReleaseAge {
		t.Fatalf("unexpected age: %s", age)
	}
}

func TestIsStalePendingReleaseSkipsFreshPendingRelease(t *testing.T) {
	now := time.Date(2026, 6, 17, 22, 0, 0, 0, time.UTC)

	rel := &helmrelease.Release{
		Info: &helmrelease.Info{
			Status:       helmrelease.StatusPendingUpgrade,
			LastDeployed: helmtime.Time{Time: now.Add(-StalePendingReleaseAge + time.Second)},
		},
	}
	stale, _ := isStalePendingRelease(rel, now)
	if stale {
		t.Fatal("expected fresh pending release not to be stale")
	}
}

func TestIsStalePendingReleaseSkipsDeployedRelease(t *testing.T) {
	now := time.Date(2026, 6, 17, 22, 0, 0, 0, time.UTC)

	rel := &helmrelease.Release{
		Info: &helmrelease.Info{
			Status:       helmrelease.StatusDeployed,
			LastDeployed: helmtime.Time{Time: now.Add(-StalePendingReleaseAge)},
		},
	}
	stale, _ := isStalePendingRelease(rel, now)
	if stale {
		t.Fatal("expected deployed release not to be stale")
	}
}

func volumeMountNames(mounts []corev1.VolumeMount) []string {
	names := make([]string, 0, len(mounts))
	for _, mount := range mounts {
		names = append(names, mount.Name)
	}
	return names
}

func volumeNames(volumes []corev1.Volume) []string {
	names := make([]string, 0, len(volumes))
	for _, volume := range volumes {
		names = append(names, volume.Name)
	}
	return names
}

// TestRemoveKernelHotfixDriftIgnoresTheHelmManagedByValue is the "before" half of
// the fix: the code used to gate on managed-by=Helm, a value the chart never
// applies, so hotfix drift was never cleaned up. A StatefulSet actually carrying
// that value is not ours and must still be left alone.
func TestRemoveKernelHotfixDriftIgnoresTheHelmManagedByValue(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding apps scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding core scheme: %v", err)
	}

	st := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kernel",
			Namespace: "schematic",
			Labels:    map[string]string{helm.ManagedByLabel: "Helm"},
		},
		Spec: appsv1.StatefulSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "kernel",
						Command: []string{"java"},
						Args:    []string{"-jar", "/hotfix/kernel-261.jar"},
					}},
				},
			},
		},
	}

	r := &Reconciler{
		client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(st).Build(),
		log:    zap.NewNop(),
	}

	if err := r.removeKernelHotfixDrift(context.Background(), "schematic"); err != nil {
		t.Fatalf("removing hotfix drift: %v", err)
	}

	var got appsv1.StatefulSet
	if err := r.client.Get(context.Background(), types.NamespacedName{Namespace: "schematic", Name: "kernel"}, &got); err != nil {
		t.Fatalf("getting statefulset: %v", err)
	}
	if len(got.Spec.Template.Spec.Containers[0].Args) == 0 {
		t.Fatal("expected a foreign Helm-managed StatefulSet to be left unchanged")
	}
}

// TestPruneStaleDeploymentsSelectsTheChartsManagedByLabel covers both halves of
// the fix on one fixture set: the old selector (managed-by=Helm) matches nothing
// the chart creates, so pruning silently no-opped forever; the corrected
// selector finds the orphan and deletes it together with its Service, ConfigMap
// and Secret.
func TestPruneStaleDeploymentsSelectsTheChartsManagedByLabel(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding apps scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding core scheme: %v", err)
	}

	chartLabels := map[string]string{
		helm.ManagedByLabel: helm.ManagedByValue,
		"helm.sh/chart":     "schematic-0.1.0",
	}
	deploy := func(name string, labels map[string]string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "schematic", Labels: labels},
		}
	}

	objs := []client.Object{
		// Orphaned by a topology scale-down: chart-labelled, no longer expected.
		deploy("gateway1", chartLabels),
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "gateway1", Namespace: "schematic"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "gateway1-config", Namespace: "schematic"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "gateway1-config", Namespace: "schematic"}},
		// Still expected.
		deploy("gateway0", chartLabels),
		// Not ours: a foreign release, and an unlabelled deployment.
		deploy("grafana", map[string]string{helm.ManagedByLabel: "Helm"}),
		deploy("adhoc", nil),
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	ctx := context.Background()

	// Before: the selector the code used to carry matches none of the chart's
	// own deployments, which is why pruning never ran.
	var oldSelectorMatches appsv1.DeploymentList
	if err := cl.List(ctx, &oldSelectorMatches, &client.ListOptions{
		Namespace:     "schematic",
		LabelSelector: labels.SelectorFromSet(labels.Set{helm.ManagedByLabel: "Helm"}),
	}); err != nil {
		t.Fatalf("listing with the old selector: %v", err)
	}
	for _, d := range oldSelectorMatches.Items {
		if d.Name == "gateway1" || d.Name == "gateway0" {
			t.Fatalf("old selector unexpectedly matched chart deployment %q", d.Name)
		}
	}

	r := &Reconciler{
		cfg: &protoOperator.Config{
			Namespace: "schematic",
			Topology:  &protoOperator.Topology{KernelNodes: 1, GatewayNodes: 1},
		},
		generator: helm.New("test", "1.2", nil, nil, nil),
		client:    cl,
		log:       zap.NewNop(),
	}

	// After: the orphan is pruned along with its config objects.
	if err := r.pruneStaleDeployments(ctx, 1); err != nil {
		t.Fatalf("pruning stale deployments: %v", err)
	}

	var remaining appsv1.DeploymentList
	if err := cl.List(ctx, &remaining, &client.ListOptions{Namespace: "schematic"}); err != nil {
		t.Fatalf("listing deployments: %v", err)
	}
	got := map[string]bool{}
	for _, d := range remaining.Items {
		got[d.Name] = true
	}
	if got["gateway1"] {
		t.Fatal("expected stale gateway1 to be pruned")
	}
	for _, keep := range []string{"gateway0", "grafana", "adhoc"} {
		if !got[keep] {
			t.Fatalf("expected %q to survive pruning, remaining: %v", keep, got)
		}
	}

	for _, obj := range []struct {
		name string
		into client.Object
	}{
		{"service", &corev1.Service{}},
		{"configmap", &corev1.ConfigMap{}},
		{"secret", &corev1.Secret{}},
	} {
		name := "gateway1"
		if obj.name != "service" {
			name = "gateway1-config"
		}
		err := cl.Get(ctx, types.NamespacedName{Name: name, Namespace: "schematic"}, obj.into)
		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected gateway1 %s to be deleted, got err = %v", obj.name, err)
		}
	}
}

func stalePendingReleaseStorage(t *testing.T, revisions ...*helmrelease.Release) *action.Configuration {
	t.Helper()

	store := helmstorage.Init(helmdriver.NewMemory())
	for _, rel := range revisions {
		if err := store.Create(rel); err != nil {
			t.Fatalf("seeding release revision %d: %v", rel.Version, err)
		}
	}

	return &action.Configuration{
		Releases:   store,
		KubeClient: &kubefake.PrintingKubeClient{Out: io.Discard},
		Log:        func(string, ...interface{}) {},
	}
}

// completedRevision is a revision an upgrade completed and a later one superseded.
func completedRevision(version int, lastDeployed time.Time) *helmrelease.Release {
	rel := releaseRevision(version, helmrelease.StatusSuperseded, lastDeployed)
	rel.Info.Description = "Upgrade complete"
	return rel
}

func releaseRevision(version int, status helmrelease.Status, lastDeployed time.Time) *helmrelease.Release {
	return &helmrelease.Release{
		Name:      releaseName,
		Namespace: "default",
		Version:   version,
		Info: &helmrelease.Info{
			Status:       status,
			LastDeployed: helmtime.Time{Time: lastDeployed},
		},
		Chart: &helmchart.Chart{
			Metadata: &helmchart.Metadata{
				Name:       releaseName,
				Version:    "0.1.0",
				APIVersion: helmchart.APIVersionV2,
			},
		},
	}
}

// Helm marks the previous revision superseded as soon as an upgrade starts, so an
// upgrade that dies before the new revision reaches deployed leaves the release with
// no deployed revision at all. Recovery must still roll back to that superseded one.
func TestRecoverStalePendingReleaseWithoutDeployedRevision(t *testing.T) {
	stale := time.Now().Add(-StalePendingReleaseAge - time.Minute)
	cfg := stalePendingReleaseStorage(t,
		releaseRevision(1, helmrelease.StatusSuperseded, stale),
		completedRevision(2, stale),
		releaseRevision(3, helmrelease.StatusPendingUpgrade, stale),
	)

	latest, err := cfg.Releases.Last(releaseName)
	if err != nil {
		t.Fatalf("reading latest revision: %v", err)
	}

	recovered, err := recoverStalePendingRelease(cfg, latest, zap.NewNop())
	if err != nil {
		t.Fatalf("recovering stale pending release: %v", err)
	}
	if !recovered {
		t.Fatal("expected stale pending release to be recovered")
	}

	deployed, err := cfg.Releases.Deployed(releaseName)
	if err != nil {
		t.Fatalf("reading deployed revision after recovery: %v", err)
	}
	if deployed.Version != 4 {
		t.Fatalf("expected rollback to create revision 4, got %d", deployed.Version)
	}
}

// A first install that crashed mid-flight leaves a pending release with no prior
// revision of any status. There is nothing to roll back to, so recovery uninstalls the
// stuck release and lets the next reconcile install from scratch.
func TestRecoverStalePendingReleaseWithoutAnyPriorRevision(t *testing.T) {
	stale := time.Now().Add(-StalePendingReleaseAge - time.Minute)
	cfg := stalePendingReleaseStorage(t,
		releaseRevision(1, helmrelease.StatusPendingInstall, stale),
	)

	latest, err := cfg.Releases.Last(releaseName)
	if err != nil {
		t.Fatalf("reading latest revision: %v", err)
	}

	recovered, err := recoverStalePendingRelease(cfg, latest, zap.NewNop())
	if err != nil {
		t.Fatalf("recovering stale pending release with no history: %v", err)
	}
	if !recovered {
		t.Fatal("expected stale pending release to be recovered")
	}

	remaining, err := cfg.Releases.Last(releaseName)
	if err == nil && remaining.Info.Status != helmrelease.StatusUninstalled {
		t.Fatalf("expected the stuck release to be uninstalled, got revision %d %s", remaining.Version, remaining.Info.Status)
	}
}

// A failed predecessor never completed, so it is not a state to return to. Recovery
// refuses and leaves the release pending rather than reaching further back.
func TestRecoverStalePendingReleaseRefusesFailedPredecessor(t *testing.T) {
	stale := time.Now().Add(-StalePendingReleaseAge - time.Minute)
	cfg := stalePendingReleaseStorage(t,
		completedRevision(1, stale),
		releaseRevision(2, helmrelease.StatusFailed, stale),
		releaseRevision(3, helmrelease.StatusPendingUpgrade, stale),
	)

	latest, err := cfg.Releases.Last(releaseName)
	if err != nil {
		t.Fatalf("reading latest revision: %v", err)
	}

	recovered, err := recoverStalePendingRelease(cfg, latest, zap.NewNop())
	if err == nil || recovered {
		t.Fatalf("recoverStalePendingRelease = (%v, %v), want a refusal", recovered, err)
	}
	if after, err := cfg.Releases.Last(releaseName); err != nil || after.Version != 3 {
		t.Fatalf("expected the release left at pending revision 3, got %v (%v)", after, err)
	}
}

// Dev, 2026-10-20: revision 48 still read deployed a week after later upgrades had
// completed, and recovery of pending 56 rolled back to it instead of to 55. The target
// is the completed revision immediately before the pending one, whatever older
// revisions claim.
func TestRollbackTargetRevisionIgnoresStaleDeployedRevision(t *testing.T) {
	stale := time.Now().Add(-StalePendingReleaseAge - time.Minute)
	cfg := stalePendingReleaseStorage(t,
		releaseRevision(48, helmrelease.StatusDeployed, stale),
		completedRevision(55, stale),
		releaseRevision(56, helmrelease.StatusPendingUpgrade, stale),
	)

	latest, err := cfg.Releases.Last(releaseName)
	if err != nil {
		t.Fatalf("reading latest revision: %v", err)
	}

	target, err := rollbackTargetRevision(cfg, latest)
	if err != nil {
		t.Fatalf("picking rollback target: %v", err)
	}
	if target.Version != 55 {
		t.Fatalf("expected revision 55 to be the rollback target, got %d", target.Version)
	}
}

// Helm can leave a failed upgrade's revision superseded (dev revision 58: superseded,
// "Upgrade ... failed: ..."). Its status alone does not make it a completed revision.
func TestRollbackTargetRevisionRefusesSupersededFailure(t *testing.T) {
	stale := time.Now().Add(-StalePendingReleaseAge - time.Minute)
	failed := releaseRevision(2, helmrelease.StatusSuperseded, stale)
	failed.Info.Description = `Upgrade "schematic" failed: timed out`
	cfg := stalePendingReleaseStorage(t,
		releaseRevision(1, helmrelease.StatusDeployed, stale),
		failed,
		releaseRevision(3, helmrelease.StatusPendingUpgrade, stale),
	)

	latest, err := cfg.Releases.Last(releaseName)
	if err != nil {
		t.Fatalf("reading latest revision: %v", err)
	}

	if target, err := rollbackTargetRevision(cfg, latest); err == nil {
		t.Fatalf("expected a refusal, got rollback target %d", target.Version)
	}
}

// With the stuck pending revision as the only history entry there is no rollback target,
// and that must be reported distinguishably from a history-query failure.
func TestRollbackTargetRevisionWithoutAnyPriorRevision(t *testing.T) {
	stale := time.Now().Add(-StalePendingReleaseAge - time.Minute)
	cfg := stalePendingReleaseStorage(t,
		releaseRevision(1, helmrelease.StatusPendingInstall, stale),
	)

	latest, err := cfg.Releases.Last(releaseName)
	if err != nil {
		t.Fatalf("reading latest revision: %v", err)
	}

	if _, err := rollbackTargetRevision(cfg, latest); !errors.Is(err, errNoRollbackTarget) {
		t.Fatalf("rollbackTargetRevision error = %v, want errNoRollbackTarget", err)
	}
}

func TestRollbackTargetRevisionPrefersDeployedRevision(t *testing.T) {
	stale := time.Now().Add(-StalePendingReleaseAge - time.Minute)
	cfg := stalePendingReleaseStorage(t,
		releaseRevision(1, helmrelease.StatusSuperseded, stale),
		releaseRevision(2, helmrelease.StatusDeployed, stale),
		releaseRevision(3, helmrelease.StatusPendingUpgrade, stale),
	)

	latest, err := cfg.Releases.Last(releaseName)
	if err != nil {
		t.Fatalf("reading latest revision: %v", err)
	}

	target, err := rollbackTargetRevision(cfg, latest)
	if err != nil {
		t.Fatalf("picking rollback target: %v", err)
	}
	if target.Version != 2 {
		t.Fatalf("expected deployed revision 2 to be the rollback target, got %d", target.Version)
	}
}

// immutableTestScheme is the scheme the immutable-field tests need: StatefulSets
// and PVCs, plus the cluster-scoped StorageClass the PVC-expansion path reads.
func immutableTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding apps scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding core scheme: %v", err)
	}
	if err := storagev1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding storage scheme: %v", err)
	}
	return scheme
}

// immutableTestChart is a one-StatefulSet stand-in for the generated chart,
// shaped like the kernel StatefulSet the generator emits: headless serviceName,
// OrderedReady pod management, an app selector and a single "data"
// volumeClaimTemplate whose size comes from values.
func immutableTestChart(t *testing.T) *helmchart.Chart {
	t.Helper()
	ch, err := helmloader.LoadFiles([]*helmloader.BufferedFile{
		{Name: "Chart.yaml", Data: []byte("apiVersion: v2\nname: schematic\nversion: 0.1.0\n")},
		{Name: "values.yaml", Data: []byte("global:\n  namespace: schematic\nkernel:\n  storage: 2Gi\n  serviceName: kernel\n")},
		{Name: "templates/kernel/statefulset.yaml", Data: []byte(`apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: kernel
  namespace: {{ .Values.global.namespace }}
  labels:
    {{ ` + "`" + `app.kubernetes.io/managed-by` + "`" + ` }}: schematic-operator
spec:
  serviceName: {{ .Values.kernel.serviceName }}
  replicas: 1
  podManagementPolicy: OrderedReady
  selector:
    matchLabels:
      app: kernel
  template:
    metadata:
      labels:
        app: kernel
    spec:
      containers:
      - name: kernel
        image: kernel:test
  volumeClaimTemplates:
  - metadata:
      name: data
    spec:
      accessModes: [ReadWriteOnce]
      resources:
        requests:
          storage: {{ .Values.kernel.storage }}
`)},
	})
	if err != nil {
		t.Fatalf("loading test chart: %v", err)
	}
	return ch
}

// immutableTestStatefulSet is the live kernel StatefulSet as the chart last
// created it: 2Gi, and carrying the server-side defaults (storageClassName,
// volumeMode) a rendered manifest never has.
//
// Its metadata is what Helm leaves on the object, not what the chart renders:
// Helm stamps its release annotations and overwrites the chart's managed-by
// label with "Helm" on every resource it installs or upgrades (checked on the
// live kernel StatefulSet, 2026-09-28).
func immutableTestStatefulSet() *appsv1.StatefulSet {
	sc := "standard"
	volumeMode := corev1.PersistentVolumeFilesystem
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kernel",
			Namespace: "schematic",
			Labels:    map[string]string{helm.ManagedByLabel: "Helm"},
			Annotations: map[string]string{
				"meta.helm.sh/release-name":      "schematic",
				"meta.helm.sh/release-namespace": "schematic",
			},
		},
		Spec: appsv1.StatefulSetSpec{
			ServiceName:         "kernel",
			PodManagementPolicy: appsv1.OrderedReadyPodManagement,
			Selector:            &metav1.LabelSelector{MatchLabels: map[string]string{"app": "kernel"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "kernel"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "kernel", Image: "kernel:test"}},
				},
			},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "data"},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					StorageClassName: &sc,
					VolumeMode:       &volumeMode,
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")},
					},
				},
			}},
		},
	}
}

func immutableTestPVC(size string) *corev1.PersistentVolumeClaim {
	sc := "standard"
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "data-kernel-0",
			Namespace: "schematic",
			// The StatefulSet controller stamps its selector's labels onto the
			// PVCs it creates from a volumeClaimTemplate.
			Labels: map[string]string{"app": "kernel"},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: &sc,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
			},
		},
	}
}

func immutableTestStorageClass(allowExpansion bool) *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:           metav1.ObjectMeta{Name: "standard"},
		Provisioner:          "test",
		AllowVolumeExpansion: &allowExpansion,
	}
}

// TestReconcileImmutableStatefulSetFieldsExpandsGrownPVC is the failure Jody hit:
// a 2Gi→8Gi bump changes volumeClaimTemplates, which Kubernetes refuses to patch
// on a live StatefulSet, and the whole combined release dies at kernel. The size
// grow alone is serviceable without recreating anything: expand the live PVC and
// leave the StatefulSet — and therefore the rest of the upgrade — alone.
// TestReconcileImmutableStatefulSetFieldsExpandsGrownPVC: a pure storage grow
// expands the live PVC in place FIRST, then still orphan-deletes the
// StatefulSet — its own template still names the old size, so leaving it alive
// would make the very next Helm upgrade hit the identical forbidden-patch
// rejection Jody's roll actually hit. Expanding before deleting means the
// recreated StatefulSet re-adopts a PVC that is already the right size.
func TestReconcileImmutableStatefulSetFieldsExpandsGrownPVC(t *testing.T) {
	scheme := immutableTestScheme(t)
	ctx := context.Background()

	var deletePolicy *metav1.DeletionPropagation
	var pvcSizeAtDelete string
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		immutableTestStatefulSet(),
		immutableTestPVC("2Gi"),
		immutableTestStorageClass(true),
	).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			var pvc corev1.PersistentVolumeClaim
			if err := c.Get(ctx, types.NamespacedName{Namespace: "schematic", Name: "data-kernel-0"}, &pvc); err == nil {
				size := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
				pvcSizeAtDelete = size.String()
			}
			var o client.DeleteOptions
			for _, opt := range opts {
				opt.ApplyToDelete(&o)
			}
			deletePolicy = o.PropagationPolicy
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()

	r := &Reconciler{client: cl, log: zap.NewNop()}

	vals := map[string]interface{}{"kernel": map[string]interface{}{"storage": "8Gi"}}
	if err := r.reconcileImmutableStatefulSetFields(ctx, "schematic", immutableTestChart(t), vals); err != nil {
		t.Fatalf("reconciling immutable fields: %v", err)
	}

	var pvc corev1.PersistentVolumeClaim
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: "schematic", Name: "data-kernel-0"}, &pvc); err != nil {
		t.Fatalf("getting pvc: %v", err)
	}
	if got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; got.String() != "8Gi" {
		t.Fatalf("expected pvc grown to 8Gi, got %s", got.String())
	}
	if pvcSizeAtDelete != "8Gi" {
		t.Fatalf("expected pvc already expanded to 8Gi before the statefulset delete, got %s", pvcSizeAtDelete)
	}

	var st appsv1.StatefulSet
	err := r.client.Get(ctx, types.NamespacedName{Namespace: "schematic", Name: "kernel"}, &st)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected statefulset to be orphan-deleted after the pvc grow, got err=%v", err)
	}
	if deletePolicy == nil || *deletePolicy != metav1.DeletePropagationOrphan {
		t.Fatalf("expected an orphan delete so pods keep running, got %v", deletePolicy)
	}
}

// TestReconcileImmutableStatefulSetFieldsReadsStorageClassFromTheAPI is
// seatrials' first volume grow (2026-11-27): a deployment's operator has a
// namespaced Role and a cache confined to its namespaces, so a cached Get of
// the cluster-scoped StorageClass waited for good on an informer that could
// never list, and the reconcile never returned: nothing was applied and
// nothing was logged. The StorageClass is read from the API server, where the
// refusal is an answer: the PVC is not expanded, and the StatefulSet is still
// recreated.
func TestReconcileImmutableStatefulSetFieldsReadsStorageClassFromTheAPI(t *testing.T) {
	scheme := immutableTestScheme(t)
	ctx := context.Background()

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		immutableTestStatefulSet(),
		immutableTestPVC("2Gi"),
	).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*storagev1.StorageClass); ok {
				t.Errorf("the StorageClass %s was read through the cache, which never answers for a cluster-scoped object", key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	api := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return apierrors.NewForbidden(schema.GroupResource{Group: "storage.k8s.io", Resource: "storageclasses"}, key.Name, errors.New("no cluster-wide rights"))
		},
	}).Build()

	r := &Reconciler{client: cl, apiReader: api, log: zap.NewNop()}

	vals := map[string]interface{}{"kernel": map[string]interface{}{"storage": "8Gi"}}
	if err := r.reconcileImmutableStatefulSetFields(ctx, "schematic", immutableTestChart(t), vals); err != nil {
		t.Fatalf("a StorageClass the operator may not read must not fail the reconcile: %v", err)
	}

	var pvc corev1.PersistentVolumeClaim
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: "schematic", Name: "data-kernel-0"}, &pvc); err != nil {
		t.Fatalf("getting pvc: %v", err)
	}
	if got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; got.String() != "2Gi" {
		t.Fatalf("expected the pvc left at 2Gi when its StorageClass cannot be read, got %s", got.String())
	}
	var st appsv1.StatefulSet
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: "schematic", Name: "kernel"}, &st); !apierrors.IsNotFound(err) {
		t.Fatalf("expected the statefulset orphan-deleted so the upgrade recreates it, got err=%v", err)
	}
}

// TestReconcileImmutableStatefulSetFieldsSkipsPVCWhoseStorageClassForbidsExpansion:
// a volume that cannot be grown is one volume's problem, not a reason to error
// the reconcile and leave the rest of the fleet un-rolled.
// TestReconcileImmutableStatefulSetFieldsSkipsPVCWhoseStorageClassForbidsExpansion:
// a volume that cannot be grown is one volume's problem, not a reason to error
// the reconcile and leave the rest of the fleet un-rolled. The StatefulSet is
// still orphan-deleted — its template disagrees with the chart regardless of
// whether the PVC itself could be resized, and leaving it live would still
// make the next Helm upgrade fail the same way — but the PVC is left at its
// old size since nothing can grow it.
func TestReconcileImmutableStatefulSetFieldsSkipsPVCWhoseStorageClassForbidsExpansion(t *testing.T) {
	scheme := immutableTestScheme(t)
	ctx := context.Background()

	r := &Reconciler{
		client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			immutableTestStatefulSet(),
			immutableTestPVC("2Gi"),
			immutableTestStorageClass(false),
		).Build(),
		log: zap.NewNop(),
	}

	vals := map[string]interface{}{"kernel": map[string]interface{}{"storage": "8Gi"}}
	if err := r.reconcileImmutableStatefulSetFields(ctx, "schematic", immutableTestChart(t), vals); err != nil {
		t.Fatalf("a non-expandable StorageClass must not fail the reconcile: %v", err)
	}

	var pvc corev1.PersistentVolumeClaim
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: "schematic", Name: "data-kernel-0"}, &pvc); err != nil {
		t.Fatalf("getting pvc: %v", err)
	}
	if got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; got.String() != "2Gi" {
		t.Fatalf("expected pvc left at 2Gi (storage class forbids expansion), got %s", got.String())
	}
	var st appsv1.StatefulSet
	err := r.client.Get(ctx, types.NamespacedName{Namespace: "schematic", Name: "kernel"}, &st)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected statefulset to be orphan-deleted even though its pvc could not grow, got err=%v", err)
	}
}

// TestReconcileImmutableStatefulSetFieldsOrphanDeletesOnForbiddenFieldChange:
// an immutable change that is not a size grow can only be applied by recreating
// the StatefulSet, which must happen with the pods orphaned so the running fleet
// is untouched.
func TestReconcileImmutableStatefulSetFieldsOrphanDeletesOnForbiddenFieldChange(t *testing.T) {
	scheme := immutableTestScheme(t)
	ctx := context.Background()

	var deletePolicy *metav1.DeletionPropagation
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		immutableTestStatefulSet(),
		immutableTestPVC("2Gi"),
		immutableTestStorageClass(true),
	).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			var o client.DeleteOptions
			for _, opt := range opts {
				opt.ApplyToDelete(&o)
			}
			deletePolicy = o.PropagationPolicy
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()

	r := &Reconciler{client: cl, log: zap.NewNop()}

	// The chart now puts kernel behind a different headless Service — an
	// immutable field with no in-place fix.
	vals := map[string]interface{}{"kernel": map[string]interface{}{"serviceName": "kernel-headless"}}
	if err := r.reconcileImmutableStatefulSetFields(ctx, "schematic", immutableTestChart(t), vals); err != nil {
		t.Fatalf("reconciling immutable fields: %v", err)
	}

	var st appsv1.StatefulSet
	err := r.client.Get(ctx, types.NamespacedName{Namespace: "schematic", Name: "kernel"}, &st)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected statefulset to be deleted, got err=%v", err)
	}
	if deletePolicy == nil || *deletePolicy != metav1.DeletePropagationOrphan {
		t.Fatalf("expected an orphan delete so pods keep running, got %v", deletePolicy)
	}
}

// TestReconcileImmutableStatefulSetFieldsLeavesUnchangedStatefulSetAlone guards
// the loop: a live StatefulSet carries server-side defaults the rendered
// manifest omits, and reading those as drift would orphan-delete the fleet on
// every 30s reconcile.
func TestReconcileImmutableStatefulSetFieldsLeavesUnchangedStatefulSetAlone(t *testing.T) {
	scheme := immutableTestScheme(t)
	ctx := context.Background()

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		immutableTestStatefulSet(),
		immutableTestPVC("2Gi"),
		immutableTestStorageClass(true),
	).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			t.Fatalf("unexpected delete of %s", obj.GetName())
			return nil
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			t.Fatalf("unexpected patch of %s", obj.GetName())
			return nil
		},
	}).Build()

	r := &Reconciler{client: cl, log: zap.NewNop()}

	// Chart default values: the same 2Gi and serviceName the live object has.
	if err := r.reconcileImmutableStatefulSetFields(ctx, "schematic", immutableTestChart(t), map[string]interface{}{}); err != nil {
		t.Fatalf("reconciling immutable fields: %v", err)
	}
}

// TestReconcileImmutableStatefulSetFieldsSkipsForeignStatefulSet: Helm's
// release annotations are the only thing establishing ownership, and deleting
// somebody else's StatefulSet would be a much worse outage than the one this
// code prevents. A same-named StatefulSet of another Helm release is not ours.
func TestReconcileImmutableStatefulSetFieldsSkipsForeignStatefulSet(t *testing.T) {
	scheme := immutableTestScheme(t)
	ctx := context.Background()

	foreign := immutableTestStatefulSet()
	foreign.Annotations = map[string]string{
		"meta.helm.sh/release-name":      "other",
		"meta.helm.sh/release-namespace": "schematic",
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		foreign,
		immutableTestPVC("2Gi"),
		immutableTestStorageClass(true),
	).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			t.Fatalf("unexpected delete of foreign %s", obj.GetName())
			return nil
		},
	}).Build()

	r := &Reconciler{client: cl, log: zap.NewNop()}

	vals := map[string]interface{}{"kernel": map[string]interface{}{"serviceName": "kernel-headless"}}
	if err := r.reconcileImmutableStatefulSetFields(ctx, "schematic", immutableTestChart(t), vals); err != nil {
		t.Fatalf("reconciling immutable fields: %v", err)
	}

	var st appsv1.StatefulSet
	if err := r.client.Get(ctx, types.NamespacedName{Namespace: "schematic", Name: "kernel"}, &st); err != nil {
		t.Fatalf("expected foreign statefulset to be left alone: %v", err)
	}
}

// TestImmutableStatefulSetDiffAgainstTheGeneratedChart runs the comparison
// against what the generator actually emits, not a hand-written stand-in. It
// pins the two things that matter in production:
//
//   - A live StatefulSet that already matches the chart reports no drift. The
//     rendered manifest omits server-side defaults (storageClassName, volumeMode)
//     and spells an empty selector matchExpressions where the stored object has
//     none; reading either as drift would orphan-delete the fleet every 30s.
//   - a live PVC smaller than the chart's is classified as a PVC expansion, so
//     the change Jody hit is serviced here and never reaches helm upgrade.
func TestImmutableStatefulSetDiffAgainstTheGeneratedChart(t *testing.T) {
	rendered, err := renderStatefulSets(generatedTestChart(t), "schematic", map[string]interface{}{})
	if err != nil {
		t.Fatalf("rendering generated chart: %v", err)
	}
	desired := rendered["kernel"]
	if desired == nil {
		t.Fatal("generated chart rendered no kernel StatefulSet")
	}

	// A live StatefulSet at the size kernel's chart asks for: 4Gi, Hyperdisk
	// Balanced's minimum (no smaller volume is ever provisioned on a C4A node).
	chartSized := func() *appsv1.StatefulSet {
		st := immutableTestStatefulSet()
		st.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("4Gi")
		return st
	}

	// In sync: the live PVC already matches kernel's chart size.
	live := chartSized()
	if fields, grown := immutableStatefulSetDiff(live, desired); len(fields) != 0 || len(grown) != 0 {
		t.Fatalf("expected no drift against the generated chart, got fields=%v grown=%v", fields, grown)
	}

	// The production failure: live is still on a smaller size than the chart.
	live = chartSized()
	live.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("1Gi")
	fields, grown := immutableStatefulSetDiff(live, desired)
	if len(fields) != 0 {
		t.Fatalf("a pure size grow must not be a forbidden-field change, got %v", fields)
	}
	if got, ok := grown["data"]; !ok || got.String() != "4Gi" {
		t.Fatalf("expected the data template recorded as grown to 4Gi, got %v", grown)
	}

	// The org-rename roll: live was created at 8Gi by f980a22's chart, and the
	// chart has since been reverted to a smaller size. A PVC cannot shrink, so this is a
	// forbidden change that only a recreate can clear, never a PVC expansion.
	live = chartSized()
	live.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("8Gi")
	fields, grown = immutableStatefulSetDiff(live, desired)
	if !slices.Equal(fields, []string{"spec.volumeClaimTemplates[data].spec.resources.requests.storage"}) || len(grown) != 0 {
		t.Fatalf("expected a storage shrink reported as forbidden, got fields=%v grown=%v", fields, grown)
	}

	// Kernel moved from Parallel to OrderedReady pod management, which
	// Kubernetes will not patch either.
	live = chartSized()
	live.Spec.PodManagementPolicy = appsv1.ParallelPodManagement
	fields, grown = immutableStatefulSetDiff(live, desired)
	if !slices.Equal(fields, []string{"spec.podManagementPolicy"}) || len(grown) != 0 {
		t.Fatalf("expected the Parallel kernel reported as a forbidden podManagementPolicy change, got fields=%v grown=%v", fields, grown)
	}
}

// TestReconcileImmutableStatefulSetFieldsRecreatesTheLiveKernel is the
// org-rename roll (2026-09-28) end to end against the generated chart: the live
// kernel StatefulSet, as Helm left it in the cluster, had an 8Gi template and
// Parallel pod management; the chart says 2Gi and OrderedReady. Helm's upgrade
// was rejected on kernel because this path never saw the object — it selected
// on the chart's managed-by label, which Helm overwrites with "Helm". The live
// object must be orphan-deleted so the upgrade can recreate it, and the 8Gi
// PVCs, which cannot shrink, must not be touched.
func TestReconcileImmutableStatefulSetFieldsRecreatesTheLiveKernel(t *testing.T) {
	scheme := immutableTestScheme(t)
	ctx := context.Background()
	ch := generatedTestChart(t)

	rendered, err := renderStatefulSets(ch, "schematic", map[string]interface{}{})
	if err != nil {
		t.Fatalf("rendering generated chart: %v", err)
	}
	live := rendered["kernel"].DeepCopy()
	live.Labels[helm.ManagedByLabel] = "Helm"
	live.Annotations = map[string]string{
		"meta.helm.sh/release-name":      "schematic",
		"meta.helm.sh/release-namespace": "schematic",
	}
	live.Spec.PodManagementPolicy = appsv1.ParallelPodManagement
	live.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("8Gi")

	var deletePolicy *metav1.DeletionPropagation
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		live,
		immutableTestPVC("8Gi"),
		immutableTestStorageClass(true),
	).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			var o client.DeleteOptions
			for _, opt := range opts {
				opt.ApplyToDelete(&o)
			}
			deletePolicy = o.PropagationPolicy
			return c.Delete(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			t.Fatalf("unexpected patch of %s: a PVC cannot shrink", obj.GetName())
			return nil
		},
	}).Build()

	r := &Reconciler{client: cl, log: zap.NewNop()}
	if err := r.reconcileImmutableStatefulSetFields(ctx, "schematic", ch, map[string]interface{}{}); err != nil {
		t.Fatalf("reconciling immutable fields: %v", err)
	}

	var st appsv1.StatefulSet
	err = r.client.Get(ctx, types.NamespacedName{Namespace: "schematic", Name: "kernel"}, &st)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected the live kernel statefulset to be deleted, got err=%v", err)
	}
	if deletePolicy == nil || *deletePolicy != metav1.DeletePropagationOrphan {
		t.Fatalf("expected an orphan delete so kernel pods keep running, got %v", deletePolicy)
	}
}

// TestReconcileTenantStatefulSetImmutableChange is #82: a deployment's chart
// renders each tenant's Stratum, a StatefulSet, into the tenant's namespace,
// and the release is upgraded from the platform namespace. A live tenant
// StatefulSet whose serviceName the chart changed must be orphan-deleted
// first like the platform's, or Kubernetes rejects the whole Helm upgrade at
// it. It is read where the chart renders it, from the API server: the
// manager's cache holds the operator's namespaces only, and the namespaces
// read are exactly those the chart renders StatefulSets into.
func TestReconcileTenantStatefulSetImmutableChange(t *testing.T) {
	const platformNs, tenantNs = "tac-prod", "tac-prod-a1b2c3d4"
	ctx := context.Background()
	ch := keptClaimsTestChart(t, &protoOperator.Config{
		Deployment: "prod",
		Tenants:    []string{"acme"},
		TenantIds:  map[string]string{"acme": "a1b2c3d4"},
		Topology:   &protoOperator.Topology{KernelNodes: 1},
	})

	rendered, err := renderStatefulSets(ch, platformNs, map[string]interface{}{})
	if err != nil {
		t.Fatalf("rendering generated chart: %v", err)
	}
	var objs []client.Object
	var tenantSet string
	renderedNs := map[string]bool{}
	for _, want := range rendered {
		live := want.DeepCopy()
		renderedNs[live.Namespace] = true
		live.Labels[helm.ManagedByLabel] = "Helm"
		live.Annotations = map[string]string{
			"meta.helm.sh/release-name":      "schematic",
			"meta.helm.sh/release-namespace": platformNs,
		}
		if live.Namespace == tenantNs {
			tenantSet = live.Name
			live.Spec.ServiceName = live.Name + "-old"
		}
		objs = append(objs, live)
	}
	if tenantSet == "" {
		t.Fatalf("guard: the chart rendered no StatefulSet in %s: %v", tenantNs, renderedNs)
	}

	var deleted []string
	var deletePolicy *metav1.DeletionPropagation
	listed := map[string]bool{}
	api := fake.NewClientBuilder().WithScheme(immutableTestScheme(t)).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			var o client.ListOptions
			o.ApplyOptions(opts)
			listed[o.Namespace] = true
			return c.List(ctx, list, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			var o client.DeleteOptions
			for _, opt := range opts {
				opt.ApplyToDelete(&o)
			}
			deletePolicy = o.PropagationPolicy
			deleted = append(deleted, obj.GetNamespace()+"/"+obj.GetName())
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	// The manager's client: its cache answers for the platform namespace only.
	cached := interceptor.NewClient(api, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			var o client.ListOptions
			o.ApplyOptions(opts)
			if o.Namespace != platformNs {
				return fmt.Errorf("unable to list: %s because of unknown namespace for the cache", o.Namespace)
			}
			return c.List(ctx, list, opts...)
		},
	})

	r := &Reconciler{client: cached, apiReader: api, log: zap.NewNop()}
	if err := r.reconcileImmutableStatefulSetFields(ctx, platformNs, ch, map[string]interface{}{}); err != nil {
		t.Fatalf("reconciling immutable fields: %v", err)
	}

	if want := []string{tenantNs + "/" + tenantSet}; !slices.Equal(deleted, want) {
		t.Fatalf("tenant StatefulSet with immutable serviceName change was not orphan-deleted alone: deleted %v, want %v", deleted, want)
	}
	if deletePolicy == nil || *deletePolicy != metav1.DeletePropagationOrphan {
		t.Fatalf("expected an orphan delete so the tenant's pods keep running, got %v", deletePolicy)
	}
	if !maps.Equal(listed, renderedNs) {
		t.Fatalf("listed StatefulSets in %v, want exactly the namespaces the chart renders into: %v", listed, renderedNs)
	}
}

// A tenant's in-memory Stratum gaining its members' claims (stratum#87) is
// not recreated: its running pods cannot gain the volume, so the recreated set
// could not replace them, and nothing moves their rows onto the claims. The
// upgrade is refused, naming every such set to delete with its pods in one
// error, and nothing is deleted, the platform's sets included.
func TestReconcileRefusesAStatefulSetGainingClaimTemplates(t *testing.T) {
	const platformNs, tenantNs = "tac-prod", "tac-prod-a1b2c3d4"
	ctx := context.Background()
	ch := keptClaimsTestChart(t, &protoOperator.Config{
		Deployment: "prod",
		Tenants:    []string{"acme"},
		TenantIds:  map[string]string{"acme": "a1b2c3d4"},
		Topology:   &protoOperator.Topology{KernelNodes: 1},
	})
	rendered, err := renderStatefulSets(ch, platformNs, map[string]interface{}{})
	if err != nil {
		t.Fatalf("rendering generated chart: %v", err)
	}
	var objs []client.Object
	for _, want := range rendered {
		live := want.DeepCopy()
		live.Labels[helm.ManagedByLabel] = "Helm"
		live.Annotations = map[string]string{
			"meta.helm.sh/release-name":      "schematic",
			"meta.helm.sh/release-namespace": platformNs,
		}
		switch live.Name {
		case "stratum-acme", "stratum-people":
			live.Spec.VolumeClaimTemplates = nil
		case "kernel":
			live.Spec.ServiceName = "kernel-old"
		}
		objs = append(objs, live)
	}
	var deleted []string
	api := fake.NewClientBuilder().WithScheme(immutableTestScheme(t)).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deleted = append(deleted, obj.GetNamespace()+"/"+obj.GetName())
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()

	r := &Reconciler{client: api, apiReader: api, log: zap.NewNop()}
	err = r.reconcileImmutableStatefulSetFields(ctx, platformNs, ch, map[string]interface{}{})
	if err == nil {
		t.Fatal("reconciling Stratum sets gaining claims: no error, want a refusal")
	}
	for _, want := range []string{"kubectl delete statefulset -n " + tenantNs + " stratum-acme)", "kubectl delete statefulset -n tac-prod-00000001 stratum-people)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %q", err, want)
		}
	}
	if len(deleted) != 0 {
		t.Fatalf("deleted %v, want nothing deleted when the upgrade is refused", deleted)
	}
}

// generatedTestChart loads the chart the generator actually emits for a
// one-kernel topology (and the people tenant's one-member stratum).
func generatedTestChart(t *testing.T) *helmchart.Chart {
	t.Helper()
	charts, err := helm.New("test", "1.2", nil, nil, nil).Generate(&protoOperator.Config{
		Namespace: "schematic",
		Topology:  &protoOperator.Topology{KernelNodes: 1},
	}, 1, false)
	if err != nil {
		t.Fatalf("generating chart: %v", err)
	}
	buffered := make([]*helmloader.BufferedFile, 0, len(charts.Files))
	for name, data := range charts.Files {
		buffered = append(buffered, &helmloader.BufferedFile{Name: name, Data: data})
	}
	ch, err := helmloader.LoadFiles(buffered)
	if err != nil {
		t.Fatalf("loading generated chart: %v", err)
	}
	return ch
}

// The operator's own release is upgraded by deploy-operator.sh's helm CLI,
// not by the reconciler. A helm process that dies without a catchable signal
// (SIGKILL, SIGHUP, a lost API connection) leaves that release pending-upgrade
// and every later upgrade refuses with "another operation is in progress".
// Recovery must work for it by name, exactly as for the fleet release.
func TestRecoverStalePendingReleaseOfAnotherRelease(t *testing.T) {
	const name = "schematic-operator"
	stale := time.Now().Add(-StalePendingReleaseAge - time.Minute)
	revisions := []*helmrelease.Release{
		completedRevision(1, stale),
		releaseRevision(2, helmrelease.StatusPendingUpgrade, stale),
	}
	for _, rel := range revisions {
		rel.Name = name
	}
	cfg := stalePendingReleaseStorage(t, revisions...)

	recovered, err := RecoverStalePendingRelease(cfg, name, zap.NewNop())
	if err != nil {
		t.Fatalf("recovering stale pending %s: %v", name, err)
	}
	if !recovered {
		t.Fatal("expected the stale pending release to be recovered")
	}
	deployed, err := cfg.Releases.Deployed(name)
	if err != nil {
		t.Fatalf("reading deployed revision after recovery: %v", err)
	}
	if deployed.Version != 3 {
		t.Fatalf("expected rollback to create revision 3, got %d", deployed.Version)
	}

	// Nothing pending (or no release at all) is not an error and changes nothing.
	if recovered, err := RecoverStalePendingRelease(cfg, name, zap.NewNop()); err != nil || recovered {
		t.Fatalf("second recovery = (%v, %v), want (false, nil)", recovered, err)
	}
	if recovered, err := RecoverStalePendingRelease(cfg, "absent", zap.NewNop()); err != nil || recovered {
		t.Fatalf("recovery of an absent release = (%v, %v), want (false, nil)", recovered, err)
	}
}

// The operator reconciles every ReconcileInterval, and Helm writes a new
// revision on every upgrade whether or not anything changed — on dev the
// release climbed past revision 100000 with no input change. A reconcile whose
// rendered manifest matches the deployed revision must not upgrade; one whose
// manifest changed still must.
func TestApplyReleaseSkipsUpgradeWhenTheRenderIsUnchanged(t *testing.T) {
	ctx := context.Background()
	cfg := stalePendingReleaseStorage(t)
	cfg.Capabilities = chartutil.DefaultCapabilities
	r := &Reconciler{
		client: fake.NewClientBuilder().WithScheme(immutableTestScheme(t)).Build(),
		log:    zap.NewNop(),
	}
	ch := generatedTestChart(t)
	vals := map[string]interface{}{"kernel0": map[string]interface{}{"config": "seed: one\n"}}

	for i := 0; i < 2; i++ {
		if err := r.applyRelease(ctx, cfg, ch, "schematic", vals, true); err != nil {
			t.Fatalf("reconcile %d: %v", i+1, err)
		}
	}
	history, err := cfg.Releases.History(releaseName)
	if err != nil {
		t.Fatalf("reading release history: %v", err)
	}
	if len(history) != 1 {
		t.Fatalf("two reconciles with identical inputs wrote %d helm revisions, want 1", len(history))
	}

	changed := map[string]interface{}{"kernel0": map[string]interface{}{"config": "seed: two\n"}}
	if err := r.applyRelease(ctx, cfg, ch, "schematic", changed, true); err != nil {
		t.Fatalf("reconcile with changed values: %v", err)
	}
	deployed, err := cfg.Releases.Deployed(releaseName)
	if err != nil {
		t.Fatalf("reading deployed revision: %v", err)
	}
	if deployed.Version != 2 {
		t.Fatalf("a changed render deployed revision %d, want 2", deployed.Version)
	}

	// The manifest an upgrade stores compares equal too, not only an install's.
	if err := r.applyRelease(ctx, cfg, ch, "schematic", changed, true); err != nil {
		t.Fatalf("reconcile after the upgrade: %v", err)
	}
	if history, err = cfg.Releases.History(releaseName); err != nil || len(history) != 2 {
		t.Fatalf("a no-op reconcile after an upgrade left %d revisions (err %v), want 2", len(history), err)
	}
}

// Until the operator has read kernel's tenant records, the chart it renders
// lists operator.yaml's tenants alone, so upgrading a running release would
// remove every record tenant's instances until the read. The release is
// installed when there is none (on a fresh cluster kernel is not up until it
// is), but a running one is left unchanged until the records are read.
func TestApplyReleaseLeavesARunningReleaseUntilTenantRecordsAreRead(t *testing.T) {
	ctx := context.Background()
	cfg := stalePendingReleaseStorage(t)
	cfg.Capabilities = chartutil.DefaultCapabilities
	r := &Reconciler{
		client: fake.NewClientBuilder().WithScheme(immutableTestScheme(t)).Build(),
		log:    zap.NewNop(),
	}
	ch := generatedTestChart(t)
	vals := map[string]interface{}{"kernel0": map[string]interface{}{"config": "seed: one\n"}}

	if err := r.applyRelease(ctx, cfg, ch, "schematic", vals, false); err != nil {
		t.Fatalf("installing before the records are read: %v", err)
	}
	if _, err := cfg.Releases.Deployed(releaseName); err != nil {
		t.Fatalf("no release installed before the records were read: %v", err)
	}

	changed := map[string]interface{}{"kernel0": map[string]interface{}{"config": "seed: two\n"}}
	if err := r.applyRelease(ctx, cfg, ch, "schematic", changed, false); err != nil {
		t.Fatalf("reconcile before the records are read: %v", err)
	}
	if history, err := cfg.Releases.History(releaseName); err != nil || len(history) != 1 {
		t.Fatalf("a reconcile before the records were read left %d revisions (err %v), want the running one alone", len(history), err)
	}

	if err := r.applyRelease(ctx, cfg, ch, "schematic", changed, true); err != nil {
		t.Fatalf("reconcile once the records are read: %v", err)
	}
	deployed, err := cfg.Releases.Deployed(releaseName)
	if err != nil {
		t.Fatalf("reading deployed revision: %v", err)
	}
	if deployed.Version != 2 {
		t.Fatalf("once the records were read the release is at revision %d, want 2", deployed.Version)
	}
}

// A fleet deployed by digest (image_digests, from images.yaml) never reads a
// resolved tag: every pinned image renders as <repository>@<digest>, and the
// pipeline, not the poller, decides when those change. Polling GitLab tags for
// it only 404s every tick, and a "new" operator tag would self-upgrade the
// operator off its pinned image. Run must not start the poller for it.
func TestRunDoesNotPollTheRegistryForADigestPinnedFleet(t *testing.T) {
	for _, tc := range []struct {
		name     string
		digests  map[string]string
		wantPoll bool
	}{
		{"digest-pinned", map[string]string{"kernel": "sha256:" + strings.Repeat("11", 32)}, false},
		{"tag-based", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			polled := false
			cl := fake.NewClientBuilder().WithScheme(immutableTestScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Secret); ok && key.Name == "gitlab-registry" {
						polled = true
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
			cfg := &protoOperator.Config{Namespace: "schematic", ImageDigests: tc.digests}
			checker := upgrade.New("1.2", "1-2", 0, "main", 0, "v1.2.1-main.1", upgrade.AllServices(), cl, "schematic-operator", zap.NewNop(), time.Hour)
			r := &Reconciler{
				cfg:       cfg,
				checker:   checker,
				generator: helm.New("1-2", "1.2", checker, nil, nil),
				client:    cl,
				log:       zap.NewNop(),
				// Nothing listens here: the initial reconcile fails and is
				// logged, which is all Run does with it.
				restCfg: &rest.Config{Host: "http://127.0.0.1:1"},
			}

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := r.Run(ctx); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if polled != tc.wantPoll {
				t.Fatalf("registry polled = %v, want %v", polled, tc.wantPoll)
			}
		})
	}
}

// stuckRevisionTestStatefulSet is immutableTestStatefulSet mid-rollout: the
// controller has recorded revision B as the one pods should run.
func stuckRevisionTestStatefulSet() *appsv1.StatefulSet {
	st := immutableTestStatefulSet()
	st.Status.CurrentRevision = "kernel-a"
	st.Status.UpdateRevision = "kernel-b"
	return st
}

// stuckRevisionTestPod is a kernel pod on revision, ready or not, whose one
// container waits with reason ("" for a running container).
func stuckRevisionTestPod(name, revision string, ready bool, reason string) *corev1.Pod {
	readyStatus := corev1.ConditionFalse
	if ready {
		readyStatus = corev1.ConditionTrue
	}
	cs := corev1.ContainerStatus{Name: "kernel", Ready: ready}
	if reason != "" {
		cs.State.Waiting = &corev1.ContainerStateWaiting{Reason: reason}
	} else {
		cs.State.Running = &corev1.ContainerStateRunning{}
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "schematic",
			Labels: map[string]string{
				"app":                                 "kernel",
				appsv1.ControllerRevisionHashLabelKey: revision,
			},
		},
		Status: corev1.PodStatus{
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: readyStatus}},
			ContainerStatuses: []corev1.ContainerStatus{cs},
		},
	}
}

func remainingPodNames(t *testing.T, cl client.Client) []string {
	t.Helper()
	var pods corev1.PodList
	if err := cl.List(context.Background(), &pods, &client.ListOptions{Namespace: "schematic"}); err != nil {
		t.Fatalf("listing pods: %v", err)
	}
	names := make([]string, 0, len(pods.Items))
	for _, p := range pods.Items {
		names = append(names, p.Name)
	}
	slices.Sort(names)
	return names
}

// Defect #15: under OrderedReady + RollingUpdate a StatefulSet never replaces
// a pod crash-looping on an old revision, so the fixed template sits unapplied
// until someone deletes the pod. Only a stuck, unready, old-revision pod goes.
func TestReplaceStuckOldRevisionPods(t *testing.T) {
	for _, tc := range []struct {
		name string
		pod  *corev1.Pod
		want []string
	}{
		{"old revision crash-looping", stuckRevisionTestPod("kernel-2", "kernel-a", false, "CrashLoopBackOff"), []string{}},
		{"old revision but ready", stuckRevisionTestPod("kernel-2", "kernel-a", true, ""), []string{"kernel-2"}},
		{"old revision still starting", stuckRevisionTestPod("kernel-2", "kernel-a", false, "ContainerCreating"), []string{"kernel-2"}},
		{"update revision crash-looping", stuckRevisionTestPod("kernel-2", "kernel-b", false, "CrashLoopBackOff"), []string{"kernel-2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(immutableTestScheme(t)).WithObjects(stuckRevisionTestStatefulSet(), tc.pod).Build()
			r := &Reconciler{client: cl, log: zap.NewNop()}

			if err := r.replaceStuckOldRevisionPods(context.Background(), "schematic"); err != nil {
				t.Fatalf("replacing stuck pods: %v", err)
			}
			if got := remainingPodNames(t, cl); !slices.Equal(got, tc.want) {
				t.Fatalf("remaining pods = %v, want %v", got, tc.want)
			}
		})
	}
}

// #61: a tenant's Stratum runs in its tenant namespace, Parallel, and is stuck
// on an old revision all the same. Helm annotates it with the release's
// namespace, the platform's, not the namespace it lives in.
func TestReplaceStuckOldRevisionPodsInTenantNamespace(t *testing.T) {
	const platformNs, tenantNs = "tac-prod", "tac-prod-a1b2c3d4"
	st := stuckRevisionTestStatefulSet()
	st.Name, st.Namespace = "stratum-acme", tenantNs
	st.Annotations["meta.helm.sh/release-namespace"] = platformNs
	st.Spec.PodManagementPolicy = appsv1.ParallelPodManagement
	st.Spec.Selector.MatchLabels = map[string]string{"app": "stratum-acme"}
	pod := stuckRevisionTestPod("stratum-acme-0", "kernel-a", false, "CrashLoopBackOff")
	pod.Namespace = tenantNs
	pod.Labels["app"] = "stratum-acme"
	cl := fake.NewClientBuilder().WithScheme(immutableTestScheme(t)).WithObjects(st, pod).Build()
	cfg := &protoOperator.Config{Deployment: "prod", Tenants: []string{"acme"}, TenantIds: map[string]string{"acme": "a1b2c3d4"}}
	r := &Reconciler{client: cl, cfg: cfg, log: zap.NewNop()}

	if err := r.replaceStuckOldRevisionPodsIn(context.Background(), cfg); err != nil {
		t.Fatalf("replacing stuck pods: %v", err)
	}
	var pods corev1.PodList
	if err := cl.List(context.Background(), &pods, &client.ListOptions{Namespace: tenantNs}); err != nil {
		t.Fatalf("listing pods: %v", err)
	}
	if len(pods.Items) != 0 {
		t.Fatalf("pods left in %s = %d, want stratum-acme-0 deleted", tenantNs, len(pods.Items))
	}
}

// One pod per StatefulSet per reconcile: the StatefulSet controller recreates
// it on the update revision, and OrderedReady gates the rest behind it.
func TestReplaceStuckOldRevisionPodsDeletesOnePodPerCall(t *testing.T) {
	cl := fake.NewClientBuilder().WithScheme(immutableTestScheme(t)).WithObjects(
		stuckRevisionTestStatefulSet(),
		stuckRevisionTestPod("kernel-1", "kernel-a", false, "CrashLoopBackOff"),
		stuckRevisionTestPod("kernel-2", "kernel-a", false, "ImagePullBackOff"),
	).Build()
	r := &Reconciler{client: cl, log: zap.NewNop()}

	if err := r.replaceStuckOldRevisionPods(context.Background(), "schematic"); err != nil {
		t.Fatalf("replacing stuck pods: %v", err)
	}
	if got := remainingPodNames(t, cl); len(got) != 1 {
		t.Fatalf("remaining pods = %v, want exactly one of the two stuck pods deleted", got)
	}
}

// A notification arriving during the first pass must reach the same loop
// before the next periodic reconciliation, even for a digest-pinned fleet.
func TestDirectoryChangeWakesReconciler(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	cfg := tenantNamespaceTestConfig()
	cfg.ImageDigests = map[string]string{"kernel": "sha256:" + strings.Repeat("11", 32)}
	changes := make(chan struct{}, 1)
	calls := 0
	r := Reconciler{cfg: cfg, log: zap.NewNop(), checker: &upgrade.Checker{}, TenantChanges: changes}
	r.configProvider = func(int32) (*ServiceConfigs, error) {
		calls++
		if calls == 1 {
			changes <- struct{}{}
		} else {
			cancel()
		}
		return nil, errors.New("stop before chart generation")
	}
	if err := r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("got %d passes and %v", calls, ctx.Err())
	}
}
