// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"errors"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/release"
	helmtime "helm.sh/helm/v3/pkg/time"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"testing"
	"time"

	"github.com/tacplus-dev/operator/pkg/helm"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	"go.uber.org/zap"
	helmloader "helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
)

func TestFreshFleetRepair(t *testing.T) {
	old := "registry.invalid/kernel@sha256:" + strings.Repeat("a", 64)
	next := "registry.invalid/kernel@sha256:" + strings.Repeat("b", 64)
	for _, tc := range []string{"correct", "pools", "stuck", "healthy", "new-revision", "wrong-owner", "pending-generation", "legacy", "unverified", "stale-image", "other-repo", "tag", "stale-revision", "foreign", "missing", "mixed", "without-marker", "tag-digest", "replaced-release", "retry-failure", "stale-pending", "failed-upgrade", "recent-pending", "changed-pending", "legacy-pending", "wrong-proof"} {
		t.Run(tc, func(t *testing.T) {
			cfg := stalePendingReleaseStorage(t)
			cfg.Capabilities = chartutil.DefaultCapabilities
			r := &Reconciler{log: zap.NewNop(), configProvider: func(int32) (*ServiceConfigs, error) { t.Fatal("queried directory"); return nil, nil }}
			g := helm.New("3-0", "3.0", nil, nil, nil)
			if tc != "legacy" {
				g = g.ForFreshFleet()
			}
			charts, err := g.Generate(&protoOperator.Config{Deployment: "prod", Topology: &protoOperator.Topology{KernelNodes: 1, GatewayNodes: 1}}, 1, tc == "pools")
			if err != nil {
				t.Fatal(err)
			}
			if tc == "mixed" {
				charts.Files["templates/tenant.yaml"] = []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: tenant-data\n  namespace: tac-prod-acme\n")
			}
			if tc == "without-marker" {
				const key = "templates/kernel/statefulset.yaml"
				charts.Files[key] = []byte(strings.ReplaceAll(string(charts.Files[key]), "kernel-installation", "missing-installation"))
			}
			files := []*helmloader.BufferedFile{}
			for k, b := range charts.Files {
				files = append(files, &helmloader.BufferedFile{Name: k, Data: b})
			}
			ch, err := helmloader.LoadFiles(files)
			if err != nil {
				t.Fatal(err)
			}
			ns := "tac-prod"
			verified := func() error { return nil }
			version := 1
			prev, target := old, next
			if tc == "missing" {
				if r.repairKernelImage(t.Context(), cfg, ns, version, prev, target, verified) == nil {
					t.Fatal("installed new release")
				}
				return
			}
			values := map[string]any{"kernel": map[string]any{"image": old}}
			if tc == "correct" {
				data, err := protoKernel.ConfigToYAML(&protoKernel.Config{TenantNamespaceDeployment: "prod"})
				if err != nil {
					t.Fatal(err)
				}
				values["kernel0"] = map[string]any{"config": string(data)}
			}
			if err := r.helmInstall(cfg, ch, ns, values); err != nil {
				t.Fatal(err)
			}
			first, err := cfg.Releases.Deployed(releaseName)
			if err != nil || strings.Count(first.Manifest, old) != 1 {
				t.Fatalf("install: %v", err)
			}
			switch tc {
			case "unverified":
				verified = func() error { return errors.New("wrong installation") }
			case "stale-image":
				prev = next
			case "other-repo":
				target = strings.Replace(next, "kernel", "other", 1)
			case "tag-digest":
				target = strings.Replace(next, "kernel@", "kernel:rolling@", 1)
			case "replaced-release":
				verified = func() error {
					first.Version++
					return cfg.Releases.Create(first)
				}
			case "tag":
				target = "registry.invalid/kernel:latest"
			case "stale-revision":
				version = 2
			case "foreign":
				ns = "tac-other"
			}
			success := false
			switch tc {
			case "correct", "pools", "stuck", "healthy", "new-revision", "wrong-owner", "pending-generation":
				success = true
			}
			spec := func(image string) corev1.PodSpec {
				return corev1.PodSpec{Containers: []corev1.Container{{Name: "kernel", Image: image}}}
			}
			st := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "kernel", Namespace: ns, UID: "sts", Generation: 2, Annotations: map[string]string{helmReleaseNameAnnotation: releaseName, helmReleaseNamespaceAnnotation: ns}},
				Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1)), Template: corev1.PodTemplateSpec{Spec: spec(next)}},
				Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2, UpdateRevision: "current"},
			}
			owner := true
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "kernel-0", Namespace: ns, UID: "pod", Labels: map[string]string{appsv1.ControllerRevisionHashLabelKey: "before"}, OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "kernel", UID: "sts", Controller: &owner}}},
				Spec:       spec(old),
				Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "kernel", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}},
			}
			switch tc {
			case "correct", "pools", "new-revision", "retry-failure", "stale-pending", "failed-upgrade":
				pod.Labels[appsv1.ControllerRevisionHashLabelKey] = "current"
				pod.Spec = spec(next)
			case "healthy":
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			case "wrong-owner":
				pod.OwnerReferences[0].UID = "foreign"
			case "pending-generation":
				st.Status.ObservedGeneration = 1
			}
			tenant := pod.DeepCopy()
			tenant.Namespace = "tac-prod-other"
			tenant.UID = "tenant"
			r.client = fake.NewClientBuilder().WithScheme(immutableTestScheme(t)).WithObjects(st, pod, tenant).Build()
			switch tc {
			case "retry-failure", "stale-pending", "failed-upgrade", "recent-pending", "changed-pending", "legacy-pending", "wrong-proof":
				interrupted := *first
				interrupted.Version = 2
				info := *first.Info
				interrupted.Info = &info
				interrupted.Info.Status = release.StatusPendingUpgrade
				interrupted.Info.LastDeployed = helmtime.Time{Time: time.Now().Add(-2 * StalePendingReleaseAge)}
				interrupted.Manifest = strings.Replace(first.Manifest, old, next, 1)
				interrupted.Config = map[string]interface{}{"kernel": map[string]interface{}{"image": next}}
				switch tc {
				case "failed-upgrade":
					interrupted.Info.Status = release.StatusFailed
				case "recent-pending":
					interrupted.Info.LastDeployed = helmtime.Now()
				case "changed-pending":
					interrupted.Manifest += "\n# changed"
				case "legacy-pending":
					interrupted.Chart = generatedTestChart(t)
				case "wrong-proof":
					verified = func() error { return errors.New("unverified") }
				}
				if err := cfg.Releases.Create(&interrupted); err != nil {
					t.Fatal(err)
				}
				wantRevision := 3
				if tc == "retry-failure" {
					printer := cfg.KubeClient.(*kubefake.PrintingKubeClient)
					cfg.KubeClient = &kubefake.FailingKubeClient{PrintingKubeClient: *printer, UpdateError: errors.New("failed update")}
					if err := r.repairKernelImage(t.Context(), cfg, ns, version, prev, target, verified); err == nil {
						t.Fatal("ignored failed replay")
					}
					cfg.KubeClient = printer
					last, err := cfg.Releases.Last(releaseName)
					if err != nil || last.Version != 3 || last.Info.Status != release.StatusFailed {
						t.Fatal("missing failed replay")
					}
					wantRevision = 4
				}
				for i := 0; i < 2; i++ {
					err = r.repairKernelImage(t.Context(), cfg, ns, version, prev, target, verified)
					allowed := tc == "retry-failure" || tc == "stale-pending" || tc == "failed-upgrade"
					if (err == nil) != allowed {
						t.Fatalf("attempt %d: %v", i, err)
					}
					last, e := cfg.Releases.Last(releaseName)
					if e != nil {
						t.Fatal(e)
					}
					if allowed {
						if last.Version != wantRevision || last.Info.Status != release.StatusDeployed || last.Manifest != interrupted.Manifest {
							t.Fatal("did not recover intended release")
						}
					} else if last.Version != 2 || last.Info.Status != interrupted.Info.Status || last.Manifest != interrupted.Manifest {
						t.Fatal("mutated rejected revision")
					}
					if e := r.client.Get(t.Context(), types.NamespacedName{Namespace: tenant.Namespace, Name: tenant.Name}, &corev1.Pod{}); e != nil {
						t.Fatal(e)
					}
				}
				return
			}
			err = r.repairKernelImage(t.Context(), cfg, ns, version, prev, target, verified)
			deleted := apierrors.IsNotFound(r.client.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "kernel-0"}, &corev1.Pod{}))
			if deleted != (tc == "stuck") {
				t.Fatalf("deleted=%v", deleted)
			}
			if e := r.client.Get(t.Context(), types.NamespacedName{Namespace: tenant.Namespace, Name: tenant.Name}, &corev1.Pod{}); e != nil {
				t.Fatal(e)
			}
			// The controller has yet to put kernel-0 on the corrected revision.
			if waits := tc == "stuck" || tc == "healthy" || tc == "pending-generation"; waits != errors.Is(err, ErrKernelNotObserved) {
				t.Fatalf("repair result: %v", err)
			} else if !waits && (err == nil) != (success && tc != "wrong-owner") {
				t.Fatalf("repair result: %v", err)
			}
			if tc == "pending-generation" {
				current := &appsv1.StatefulSet{}
				if err := r.client.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "kernel"}, current); err != nil {
					t.Fatal(err)
				}
				current.Status.ObservedGeneration = current.Generation
				if err := r.client.Status().Update(t.Context(), current); err != nil {
					t.Fatal(err)
				}
				if err := r.repairKernelImage(t.Context(), cfg, ns, version, prev, target, verified); !errors.Is(err, ErrKernelNotObserved) {
					t.Fatal(err)
				}
				if !apierrors.IsNotFound(r.client.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "kernel-0"}, &corev1.Pod{})) {
					t.Fatal("retry left old failed pod")
				}
			}
			want, revision := first.Manifest, 1
			if tc == "replaced-release" {
				revision = 2
			}
			if success {
				want = strings.Replace(want, old, next, 1)
				revision = 2
			}
			last, err := cfg.Releases.Last(releaseName)
			if err != nil || last.Version != revision || last.Manifest != want {
				t.Fatalf("unexpected manifest or revision %v", err)
			}
			if tc == "correct" && (last.Chart.Metadata.Annotations["tacplus.dev/ownership"] != "fleet-v1" ||
				last.Config["kernel0"].(map[string]any)["config"] != values["kernel0"].(map[string]any)["config"]) {
				t.Fatal("repair changed fleet ownership or Kernel provisioning")
			}
		})
	}
}
