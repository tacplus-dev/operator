// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"helm.sh/helm/v3/pkg/kube"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/releaseutil"
	helmtime "helm.sh/helm/v3/pkg/time"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	"github.com/tacplus-dev/operator/pkg/deployment"
	"github.com/tacplus-dev/operator/pkg/reconciler"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
)

// helmWrites records the objects Helm would write and applies the kernel
// StatefulSet's to the fake cluster, as its controller would then observe it.
type helmWrites struct {
	kubefake.PrintingKubeClient
	t       *testing.T
	kube    client.Client
	err     error // before writing
	cut     error // after writing
	objects []string
	lagging chan func() // takes the controller's observation of the next update
}

func (h *helmWrites) Build(r io.Reader, _ bool) (kube.ResourceList, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var out kube.ResourceList
	for _, doc := range releaseutil.SplitManifests(string(data)) {
		var obj metav1.PartialObjectMetadata
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			return nil, err
		}
		if obj.Kind == "StatefulSet" && obj.Name == "kernel" {
			var st appsv1.StatefulSet
			if err := yaml.Unmarshal([]byte(doc), &st); err != nil {
				return nil, err
			}
			out = append(out, &resource.Info{Namespace: obj.Namespace, Name: obj.Name, Object: &st, Mapping: &meta.RESTMapping{GroupVersionKind: obj.GroupVersionKind()}})
			continue
		}
		out = append(out, &resource.Info{Namespace: obj.Namespace, Name: obj.Name, Object: &obj, Mapping: &meta.RESTMapping{
			GroupVersionKind: schema.FromAPIVersionAndKind(obj.APIVersion, obj.Kind)}})
	}
	return out, nil
}

func (h *helmWrites) Update(original, target kube.ResourceList, _ bool) (*kube.Result, error) {
	if h.err != nil {
		return &kube.Result{}, h.err
	}
	for _, i := range original.Difference(target) {
		h.objects = append(h.objects, "delete "+i.Name)
	}
	for _, i := range target {
		h.objects = append(h.objects, i.Mapping.GroupVersionKind.Kind+"/"+i.Namespace+"/"+i.Name)
		next, ok := i.Object.(*appsv1.StatefulSet)
		if !ok {
			continue
		}
		var st appsv1.StatefulSet
		// Like Helm, whatever the original says, correct what is live.
		if err := h.kube.Get(context.Background(), client.ObjectKeyFromObject(next), &st); err != nil {
			return &kube.Result{}, err
		}
		st.Spec.Template = next.Spec.Template
		st.Generation++
		if err := h.kube.Update(context.Background(), &st); err != nil {
			return &kube.Result{}, err
		}
		observe := func() {
			st.Status = appsv1.StatefulSetStatus{ObservedGeneration: st.Generation, UpdateRevision: "corrected"}
			if err := h.kube.Status().Update(context.Background(), &st); err != nil {
				h.t.Error(err)
			}
		}
		if h.lagging == nil {
			observe()
		} else {
			h.lagging <- observe
		}
	}
	return &kube.Result{Updated: target}, h.cut
}

func offlineDirectory(context.Context) (*protoKernel.TenantDirectorySnapshot, error) {
	return nil, status.Error(codes.Unavailable, "kernel is down")
}

// pinKernel is doc with its kernel image replaced.
func pinKernel(t *testing.T, doc []byte, digest string) []byte {
	t.Helper()
	uc, err := ParseUniConfig(doc)
	if err != nil {
		t.Fatal(err)
	}
	var op map[string]any
	if err := yaml.Unmarshal([]byte(uc.Operator), &op); err != nil {
		t.Fatal(err)
	}
	op["image_digests"].(map[string]any)["kernel"] = digest
	data, err := yaml.Marshal(op)
	if err != nil {
		t.Fatal(err)
	}
	uc.Operator = string(data)
	return mustUniConfigYAML(t, uc)
}

// brokenFleet is an installed fleet, taken over by the operator or not, whose
// kernel image cannot be pulled. Its tenants' claims and Stratum are live.
type brokenFleet struct {
	takeover
	helm              *helmWrites
	doc, pinned       []byte
	repair            KernelRepair
	tids              map[string]string
	revision          int
	manifest, tenants string
}

// brokenDocument is made once: every fleet starts from the same one.
var brokenDocument []byte

func newBrokenFleet(t *testing.T, legacy, takenOver bool) *brokenFleet {
	t.Helper()
	poll, pending := repairPoll, repairPendingPoll
	t.Cleanup(func() { repairPoll, repairPendingPoll = poll, pending })
	repairPoll, repairPendingPoll = 10*time.Millisecond, 10*time.Millisecond
	r := fixtureReceipt()
	r.namespace = "tac-prod"
	const next = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	// The failed image is itself pinned, as a fleet's document pins every image.
	if brokenDocument == nil {
		brokenDocument = pinKernel(t, takeoverDocument(t, r, withTenantServices), "sha256:"+strings.Repeat("a", 64))
	}
	doc := brokenDocument
	f := &brokenFleet{takeover: installTakeover(t, r, doc, legacy), doc: doc, pinned: pinKernel(t, doc, next), tids: typedFixtureConfig().TenantIds}
	if takenOver {
		if err := f.takeover.reconcile(t, doc, tenantDirectory(f.tids)); err != nil {
			t.Fatal(err)
		}
	}
	f.helm = &helmWrites{PrintingKubeClient: kubefake.PrintingKubeClient{Out: io.Discard}, t: t, kube: f.kube}
	f.cfg.KubeClient = f.helm
	var st appsv1.StatefulSet
	if err := f.kube.Get(t.Context(), client.ObjectKey{Namespace: r.namespace, Name: "kernel"}, &st); err != nil {
		t.Fatal(err)
	}
	old := st.Spec.Template.Spec.Containers[0].Image
	repo, _, _ := strings.Cut(old, "@")
	last := f.last(t)
	f.revision, f.manifest = last.Version, last.Manifest
	f.repair = KernelRepair{Namespace: r.namespace, Revision: last.Version, Current: old, Approved: repo + "@" + next}
	f.create(t, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kernel-0", Namespace: r.namespace, UID: "pod", Labels: map[string]string{appsv1.ControllerRevisionHashLabelKey: "broken"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "kernel", UID: st.UID, Controller: ptr.To(true)}}},
		Spec:   st.Spec.Template.Spec,
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "kernel", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}}})
	for tenant, tid := range f.tids {
		ns := deployment.TenantNamespace("prod", tid)
		f.create(t, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-stratum-" + tenant + "-0", Namespace: ns}})
		// Its live scale differs from the chart's: a repair must not put it back.
		f.create(t, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "stratum-" + tenant, Namespace: ns}, Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(7))}})
	}
	f.kube = interceptor.NewClient(f.kube.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if err := c.Delete(ctx, obj, opts...); err != nil || obj.GetName() != "kernel-0" || len(obj.GetFinalizers()) != 0 {
			return err
		}
		return c.Create(ctx, replacementPod())
	}})
	f.document(t, f.pinned)
	f.tenants = f.tenantObjects(t)
	return f
}

// reconcile is a pass of the operator. Its Helm writes are not the repair's.
func (f *brokenFleet) reconcile(t *testing.T, doc []byte, fetch func(context.Context) (*protoKernel.TenantDirectorySnapshot, error)) error {
	t.Helper()
	cfg := *f.cfg
	cfg.KubeClient = &f.helm.PrintingKubeClient
	return takeover{&cfg, f.kube}.reconcile(t, doc, fetch)
}

func (f *brokenFleet) create(t *testing.T, obj client.Object) {
	t.Helper()
	if err := f.kube.Create(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
}

// document replaces the uni-config Secret.
func (f *brokenFleet) document(t *testing.T, doc []byte) {
	t.Helper()
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: UniConfigSecretName, Namespace: "tac-prod"}}
	if err := client.IgnoreNotFound(f.kube.Delete(t.Context(), s.DeepCopy())); err != nil {
		t.Fatal(err)
	}
	s.Data = map[string][]byte{UniConfigSecretKey: doc}
	f.create(t, s)
}

func (f *brokenFleet) tenantObjects(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	for _, tenant := range slices.Sorted(maps.Keys(f.tids)) {
		var claims corev1.PersistentVolumeClaimList
		var sets appsv1.StatefulSetList
		ns := client.InNamespace(deployment.TenantNamespace("prod", f.tids[tenant]))
		if err := errors.Join(f.kube.List(t.Context(), &claims, ns), f.kube.List(t.Context(), &sets, ns)); err != nil {
			t.Fatal(err)
		}
		if len(claims.Items) != 1 || len(sets.Items) != 1 {
			t.Fatal("lost a tenant's objects")
		}
		out.WriteString(claims.Items[0].String() + sets.Items[0].String())
	}
	return out.String()
}

func (f *brokenFleet) correct(t *testing.T) error {
	t.Helper()
	return f.correctWithin(t, 20*time.Second)
}

func (f *brokenFleet) correctWithin(t *testing.T, limit time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	return repairFreshKernel(ctx, f.cfg, f.kube, f.repair, func(context.Context) error { return nil })
}

// replacementPod is what the StatefulSet's controller creates once the pod on
// the failed image is gone.
func replacementPod() *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kernel-0", Namespace: "tac-prod", UID: "pod-2", Labels: map[string]string{appsv1.ControllerRevisionHashLabelKey: "corrected"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "kernel", UID: "kernel", Controller: ptr.To(true)}}}}
}

func (f *brokenFleet) kernelPod(t *testing.T) *corev1.Pod {
	t.Helper()
	var p corev1.Pod
	if err := f.kube.Get(t.Context(), client.ObjectKey{Namespace: "tac-prod", Name: "kernel-0"}, &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func (f *brokenFleet) failedPodGone(t *testing.T) bool {
	t.Helper()
	return f.kernelPod(t).UID != "pod"
}

func TestRepairKernelProvisionedFleet(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	f := newBrokenFleet(t, false, false)
	initial := f.last(t)
	k := fleetKernelConfig(t, initial.Config)
	if k.GetInstallation() == nil || k.GetTenantNamespaceDeployment() != "prod" {
		t.Fatal("expected a bound Kernel-provisioned installation")
	}
	bootstrap := initial.Config["kernel0"].(map[string]any)["config"]
	for range 2 {
		if err := f.correct(t); err != nil {
			t.Fatal(err)
		}
		fixed := f.last(t)
		if fixed.Version != f.revision+1 || fixed.Info.Status != release.StatusDeployed ||
			fixed.Chart.Metadata.Annotations["tacplus.dev/ownership"] != "fleet-v1" ||
			fixed.Config["kernel0"].(map[string]any)["config"] != bootstrap ||
			fixed.Manifest != strings.Replace(f.manifest, f.repair.Current, f.repair.Approved, 1) {
			t.Fatal("repair changed more than the Kernel image")
		}
	}
	if !f.failedPodGone(t) || !slices.Equal(f.helm.objects, []string{"StatefulSet/tac-prod/kernel"}) || f.tenantObjects(t) != f.tenants {
		t.Fatal("expected only the failed Kernel to be replaced")
	}
	if err := f.reconcile(t, f.pinned, tenantDirectory(f.tids)); err == nil || !strings.Contains(err.Error(), "owner-managed release") || f.last(t).Version != f.revision+1 {
		t.Fatalf("expected refusal after repair, got %v", err)
	}
}

// A failed kernel image is corrected with the tenant directory offline, before
// and after the operator took the release over. Only the kernel StatefulSet is
// written. The operator then finds nothing to change while the directory is
// offline or back, and one still on the previous document reverts the image,
// which is why the repair requires it stopped.
func TestRepairWithDirectoryOffline(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	for name, takenOver := range map[string]bool{"installed": false, "taken-over": true} {
		t.Run(name, func(t *testing.T) {
			f := newBrokenFleet(t, true, takenOver)
			if manifestObjects(t, f.last(t))["StatefulSet/tac-prod-"+f.tids["acme"]+"/stratum-acme"] != "" != takenOver {
				t.Fatal("unexpected tenant workloads in the release")
			}
			if err := f.reconcile(t, f.doc, offlineDirectory); err != nil || f.last(t).Version != f.revision {
				t.Fatalf("the operator acted without the directory: %v", err)
			}
			if err := f.correct(t); err != nil {
				t.Fatal(err)
			}
			if !f.failedPodGone(t) {
				t.Error("the pod on the failed image is still there")
			}
			// Repeating the repair changes nothing.
			if err := f.correct(t); err != nil {
				t.Fatalf("repeated repair: %v", err)
			}
			fixed := f.last(t)
			if fixed.Version != f.revision+1 || fixed.Info.Status != release.StatusDeployed || fixed.Manifest != strings.Replace(f.manifest, f.repair.Current, f.repair.Approved, 1) {
				t.Fatalf("revision %d is %s, not the corrected release", fixed.Version, fixed.Info.Status)
			}
			if !slices.Equal(f.helm.objects, []string{"StatefulSet/tac-prod/kernel"}) {
				t.Errorf("the repair wrote %v", f.helm.objects)
			}
			if f.tenantObjects(t) != f.tenants {
				t.Error("tenant objects changed")
			}
			if err := f.reconcile(t, f.pinned, offlineDirectory); err != nil || f.last(t).Version != fixed.Version {
				t.Fatalf("the operator acted without the directory: %v", err)
			}
			if err := f.reconcile(t, f.pinned, tenantDirectory(f.tids)); err != nil {
				t.Fatal(err)
			}
			image := func() string {
				var st appsv1.StatefulSet
				if err := yaml.Unmarshal([]byte(manifestObjects(t, f.last(t))["StatefulSet/tac-prod/kernel"]), &st); err != nil {
					t.Fatal(err)
				}
				return st.Spec.Template.Spec.Containers[0].Image
			}
			want := fixed.Version
			if !takenOver {
				want++ // its first pass takes the corrected release over
			}
			if f.last(t).Version != want || image() != f.repair.Approved {
				t.Fatalf("on the pinned document the operator left revision %d on %s", f.last(t).Version, image())
			}
			if err := f.reconcile(t, f.doc, tenantDirectory(f.tids)); err != nil || image() != f.repair.Current {
				t.Fatalf("the operator on the previous document left %s: %v", image(), err)
			}
		})
	}
}

// A repair Helm could not finish is finished by the same command, again
// without touching a tenant, and one whose StatefulSet is not observed yet
// waits instead of failing.
func TestRepairFinishesOwnAttempt(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	f := newBrokenFleet(t, true, true)
	f.helm.err = errors.New("API error")
	if err := f.correct(t); err == nil || strings.Contains(err.Error(), "API error") || f.last(t).Info.Status != release.StatusFailed {
		t.Fatalf("failed update left %s: %v", f.last(t).Info.Status, err)
	}
	f.helm.err, f.helm.lagging = nil, make(chan func(), 1)
	go func() {
		observe := <-f.helm.lagging
		time.Sleep(100 * time.Millisecond)
		observe()
	}()
	if err := f.correct(t); err != nil {
		t.Fatal(err)
	}
	if last := f.last(t); last.Version != f.revision+2 || last.Info.Status != release.StatusDeployed || !strings.Contains(last.Manifest, f.repair.Approved) {
		t.Fatalf("revision %d is %s", last.Version, last.Info.Status)
	}
	if !slices.Equal(f.helm.objects, []string{"StatefulSet/tac-prod/kernel"}) || !f.failedPodGone(t) || f.tenantObjects(t) != f.tenants {
		t.Fatalf("the replay wrote %v", f.helm.objects)
	}
}

// The ninth attempt from the pinned revision still passes, and passes again when
// repeated. There is no tenth.
func TestRepairLimitsAttempts(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	for failed, want := range map[int]string{8: "", 9: "every attempt from the pinned revision failed"} {
		t.Run(strconv.Itoa(failed), func(t *testing.T) {
			f := newBrokenFleet(t, true, true)
			f.helm.err = errors.New("refused")
			for range failed {
				if err := f.correct(t); err == nil {
					t.Fatal("ignored the failure")
				}
			}
			f.helm.err = nil
			for range 2 {
				err := f.correct(t)
				last := f.last(t)
				if want == "" && (err != nil || last.Info.Status != release.StatusDeployed) || want != "" && (err == nil || err.Error() != want) || last.Version != f.revision+9 {
					t.Fatalf("after %d failed attempts, revision %d is %s: %v", failed, last.Version, last.Info.Status, err)
				}
			}
		})
	}
}

// A job killed between Helm's writes leaves a pending revision, over a kernel
// StatefulSet that was corrected or not. The same command then waits until that
// attempt is stale and applies it again, so the release and the live kernel
// agree.
func TestRepairFinishesInterruptedWrite(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	for name, tc := range map[string]struct {
		written    bool // the StatefulSet was corrected
		superseded bool // and Helm had already superseded the revision before
		replay     bool // the first attempt failed and its replay was the one killed
	}{
		"before-statefulset": {},
		"after-statefulset":  {written: true},
		"before-deployed":    {written: true, superseded: true},
		"during-replay":      {replay: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBrokenFleet(t, true, true)
			stopped := errors.New("killed")
			if tc.written {
				f.helm.cut = stopped
			} else {
				f.helm.err = stopped
			}
			if err := f.correct(t); err == nil {
				t.Fatal("ignored the interruption")
			}
			attempts, killed := 1, release.StatusPendingUpgrade
			if tc.replay {
				if err := f.correct(t); err == nil {
					t.Fatal("ignored the interruption")
				}
				attempts, killed = 2, release.StatusPendingRollback
			}
			f.helm.err, f.helm.cut = nil, nil
			live := func() string {
				var st appsv1.StatefulSet
				if err := f.kube.Get(t.Context(), client.ObjectKey{Namespace: "tac-prod", Name: "kernel"}, &st); err != nil {
					t.Fatal(err)
				}
				return st.Spec.Template.Spec.Containers[0].Image
			}
			if (live() == f.repair.Approved) != tc.written {
				t.Fatalf("interrupted with the kernel on %s", live())
			}
			pending := func(since time.Time) {
				rel := *f.last(t)
				rel.Info = &release.Info{Status: killed, Description: "interrupted", LastDeployed: helmtime.Time{Time: since}}
				if err := f.cfg.Releases.Update(&rel); err != nil {
					t.Fatal(err)
				}
			}
			if tc.superseded {
				prev, err := f.cfg.Releases.Get("schematic", f.revision)
				if err != nil {
					t.Fatal(err)
				}
				done, info := *prev, *prev.Info
				info.Status, done.Info = release.StatusSuperseded, &info
				if err := f.cfg.Releases.Update(&done); err != nil {
					t.Fatal(err)
				}
			}
			pending(time.Now())
			if err := f.correctWithin(t, time.Second); !errors.Is(err, reconciler.ErrRepairPending) || !errors.Is(err, context.DeadlineExceeded) || f.last(t).Version != f.revision+attempts {
				t.Fatalf("did not wait for the interrupted attempt: %v", err)
			}
			pending(time.Now().Add(-reconciler.StalePendingReleaseAge))
			if err := f.correct(t); err != nil {
				t.Fatal(err)
			}
			last := f.last(t)
			if last.Info.Status != release.StatusDeployed || last.Manifest != strings.Replace(f.manifest, f.repair.Current, f.repair.Approved, 1) || live() != f.repair.Approved {
				t.Fatalf("revision %d is %s with the kernel on %s", last.Version, last.Info.Status, live())
			}
			if deployed, err := f.cfg.Releases.DeployedAll("schematic"); err != nil || len(deployed) != 1 || deployed[0].Version != last.Version {
				t.Errorf("deployed revisions %v, want %d alone: %v", deployed, last.Version, err)
			}
			if !f.failedPodGone(t) || f.tenantObjects(t) != f.tenants {
				t.Error("the failed pod remains or a tenant changed")
			}
			// The operator, started again, has nothing to recover or change.
			for _, fetch := range []func(context.Context) (*protoKernel.TenantDirectorySnapshot, error){offlineDirectory, tenantDirectory(f.tids)} {
				if err := f.reconcile(t, f.pinned, fetch); err != nil || f.last(t).Version != last.Version {
					t.Fatalf("the operator left revision %d: %v", f.last(t).Version, err)
				}
			}
			// A kernel changed behind the release's back is refused, not waited for.
			var st appsv1.StatefulSet
			if err := f.kube.Get(t.Context(), client.ObjectKey{Namespace: "tac-prod", Name: "kernel"}, &st); err != nil {
				t.Fatal(err)
			}
			st.Spec.Template.Spec.Containers[0].Image = f.repair.Current
			if err := f.kube.Update(t.Context(), &st); err != nil {
				t.Fatal(err)
			}
			if err := f.correct(t); err == nil || !strings.Contains(err.Error(), "live kernel is not the corrected release's") {
				t.Fatalf("release and live kernel differ: %v", err)
			}
		})
	}
}

// Every refusal leaves the release and the cluster as they were.
func TestRepairRefuses(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	operator := func(replicas *int32) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "schematic-operator", Namespace: "tac-prod"}, Spec: appsv1.DeploymentSpec{Replicas: replicas}}
	}
	rewrite := func(change func(*release.Release)) func(*testing.T, *brokenFleet) {
		return func(t *testing.T, f *brokenFleet) {
			rel := *f.last(t)
			ch, md := *rel.Chart, *rel.Chart.Metadata
			ch.Metadata, rel.Chart = &md, &ch
			change(&rel)
			if err := f.cfg.Releases.Update(&rel); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		change func(*testing.T, *brokenFleet)
		want   string
	}{
		"operator-running": {func(t *testing.T, f *brokenFleet) { f.create(t, operator(ptr.To(int32(1)))) }, "operator is running"},
		"operator-default": {func(t *testing.T, f *brokenFleet) { f.create(t, operator(nil)) }, "operator is running"},
		"operator-stopping": {func(t *testing.T, f *brokenFleet) {
			f.create(t, operator(ptr.To(int32(0))))
			f.create(t, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "schematic-operator-x", Namespace: "tac-prod", Labels: map[string]string{"app": "schematic-operator"}}})
		}, "operator is running"},
		"operator-unreadable": {func(_ *testing.T, f *brokenFleet) {
			f.kube = interceptor.NewClient(f.kube.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, key.Name, nil)
				}
				return c.Get(ctx, key, obj, opts...)
			}})
		}, "cannot read the in-cluster operator's Deployment"},
		"pods-unlistable": {func(_ *testing.T, f *brokenFleet) {
			f.kube = interceptor.NewClient(f.kube.(client.WithWatch), interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", nil)
			}})
		}, "cannot list the in-cluster operator's pods"},
		"unpinned": {func(t *testing.T, f *brokenFleet) { f.document(t, f.doc) }, "does not pin the approved kernel image"},
		"other-deployment": {func(t *testing.T, f *brokenFleet) {
			f.document(t, bytes.Replace(f.pinned, []byte("deployment: prod"), []byte("deployment: test"), 1))
		}, "does not pin the approved kernel image"},
		"bad-document": {func(t *testing.T, f *brokenFleet) { f.document(t, []byte("DOCUMENT-SENTINEL: x")) }, "does not hold a valid document"},
		"no-document": {func(t *testing.T, f *brokenFleet) {
			if err := f.kube.Delete(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: UniConfigSecretName, Namespace: "tac-prod"}}); err != nil {
				t.Fatal(err)
			}
		}, "cannot read the uni-config Secret"},
		"unbound": {rewrite(func(rel *release.Release) { rel.Config = nil }), "revision of a fresh installation"},
		"unknown-owner": {rewrite(func(rel *release.Release) {
			rel.Chart.Metadata.Annotations = map[string]string{"tacplus.dev/ownership": "fleet-v2"}
		}), "revision of a fresh installation"},
		"failed-release": {rewrite(func(rel *release.Release) { rel.Info = &release.Info{Status: release.StatusFailed} }), "revision of a fresh installation"},
		"changed-tenant": {rewrite(func(rel *release.Release) {
			rel.Manifest = strings.Replace(rel.Manifest, "stratum-acme", "stratum-other", 1)
		}), "beyond the kernel image"},
		"other-image": {func(_ *testing.T, f *brokenFleet) {
			f.repair.Current = strings.Replace(f.repair.Current, "aaa", "ccc", 1)
		}, "beyond the kernel image"},
		"other-revision": {func(_ *testing.T, f *brokenFleet) { f.repair.Revision-- }, ""},
		"other-repo": {func(_ *testing.T, f *brokenFleet) {
			f.repair.Approved = strings.Replace(f.repair.Approved, "/kernel@", "/other/kernel@", 1)
		}, "same kernel repository"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBrokenFleet(t, true, true)
			tc.change(t, f)
			before := f.last(t)
			err := f.correct(t)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "SENTINEL") {
				t.Fatalf("repair result: %v", err)
			}
			if last := f.last(t); last.Version != before.Version || last.Manifest != before.Manifest || len(f.helm.objects) != 0 || f.failedPodGone(t) {
				t.Fatal("a refused repair changed the fleet")
			}
		})
	}
	t.Run("operator-scaled-down", func(t *testing.T) {
		f := newBrokenFleet(t, true, true)
		f.create(t, operator(ptr.To(int32(0))))
		if err := f.correct(t); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unverified", func(t *testing.T) {
		f := newBrokenFleet(t, true, true)
		denied := errors.New("binding denied")
		err := repairFreshKernel(t.Context(), f.cfg, f.kube, f.repair, func(context.Context) error { return denied })
		if !errors.Is(err, denied) || f.last(t).Version != f.revision {
			t.Fatalf("unverified repair: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		verify := func(context.Context) error { t.Fatal("reached the owner"); return nil }
		if RepairFreshKernel(t.Context(), &rest.Config{}, f.repair, verify) == nil || RepairFreshKernel(ctx, &rest.Config{}, f.repair, nil) == nil {
			t.Fatal("repaired without a deadline or a verifier")
		}
	})
}

// A failed kernel may also run without ever becoming ready. The repair replaces
// that pod too, and does not pass while the old one is still terminating.
func TestRepairReplacesUnreadyPod(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	f := newBrokenFleet(t, true, true)
	p := f.kernelPod(t)
	p.Finalizers = []string{"test.invalid/hold"}
	if err := f.kube.Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	p.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	if err := f.kube.Status().Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.correctWithin(t, time.Second); !errors.Is(err, reconciler.ErrKernelNotObserved) {
			t.Fatalf("passed with the failed pod still there: %v", err)
		}
		if p = f.kernelPod(t); p.DeletionTimestamp == nil {
			t.Fatal("the running pod on the failed image was not deleted")
		}
	}
	p.Finalizers = nil
	if err := f.kube.Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	f.create(t, replacementPod())
	if err := f.correct(t); err != nil {
		t.Fatal(err)
	}
}

// The failed pod may change or go between the repair's read and its delete.
func TestRepairWaitsOutPodRaces(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	f := newBrokenFleet(t, true, true)
	pods := schema.GroupResource{Resource: "pods"}
	races := []error{apierrors.NewConflict(pods, "kernel-0", nil), apierrors.NewNotFound(pods, "kernel-0")}
	f.kube = interceptor.NewClient(f.kube.(client.WithWatch), interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if len(races) != 0 {
			err := races[0]
			races = races[1:]
			return err
		}
		return c.Delete(ctx, obj, opts...)
	}})
	if err := f.correct(t); err != nil || len(races) != 0 || !f.failedPodGone(t) {
		t.Fatalf("%d races left, failed pod gone %v: %v", len(races), f.failedPodGone(t), err)
	}
}

// The operator's chart names its Deployment and labels its pods as the repair
// looks for them.
func TestRepairFindsOperator(t *testing.T) {
	chart, err := os.ReadFile("../../helm/templates/deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\nmetadata:\n  name: schematic-operator\n", "\n    metadata:\n      labels:\n        app: schematic-operator\n"} {
		if !strings.Contains(string(chart), want) {
			t.Errorf("the chart lacks %q", want)
		}
	}
}
