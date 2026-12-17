package reconciler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tacplus-dev/operator/pkg/upgrade"
	"go.uber.org/zap"
	"helm.sh/helm/v3/pkg/chartutil"
	helmrelease "helm.sh/helm/v3/pkg/release"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPinnedFleetRelease(t *testing.T) {
	ctx := context.Background()
	cfg := stalePendingReleaseStorage(t)
	cfg.Capabilities = chartutil.DefaultCapabilities
	r := &Reconciler{client: fake.NewClientBuilder().WithScheme(immutableTestScheme(t)).Build(), log: zap.NewNop()}
	ch := generatedTestChart(t)
	ch.Metadata.AppVersion = "3-0"
	if err := r.applyRelease(ctx, cfg, ch, "schematic", nil, false); err != nil {
		t.Fatalf("fresh startup before tenant discovery: %v", err)
	}
	for _, line := range []string{"4-0", "3-1", "2-9"} {
		next := generatedTestChart(t)
		next.Metadata.AppVersion = line
		if err := r.applyRelease(ctx, cfg, next, "schematic", nil, true); err == nil {
			t.Errorf("allowed rolling replacement 3-0 to %s", line)
		}
	}
	if h, err := cfg.Releases.History(releaseName); err != nil || len(h) != 1 {
		t.Fatalf("history after refusal %d: %v", len(h), err)
	}
}

func TestOperatorUpgradePinnedLine(t *testing.T) {
	for _, tt := range []struct {
		name, image    string
		observed       int64
		block, waiting bool
	}{
		{"major", "registry:5000/example/operator:v4.0.1-main.2", 1, true, false},
		{"minor", "registry:5000/example/operator:v3.1.1-main.2", 1, true, false},
		{"pinned digest", "registry:5000/example/operator@sha256:" + strings.Repeat("a", 64), 1, true, false},
		{"stale generation", "registry:5000/example/operator:v3.0.2-main.2", 0, false, true},
		{"ready", "registry:5000/example/operator:v3.0.2-main.2", 1, false, false},
		{"same line", "registry:5000/example/operator:v3.0.1-main.2", 1, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			name := types.NamespacedName{Name: "schematic-operator", Namespace: "platform"}
			var one int32 = 1
			dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace, Generation: 1},
				Spec:   appsv1.DeploymentSpec{Replicas: &one, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: name.Name, Image: tt.image}}}}},
				Status: appsv1.DeploymentStatus{ObservedGeneration: tt.observed, Replicas: 1, ReadyReplicas: 1, AvailableReplicas: 1, UpdatedReplicas: 1}}
			cl := fake.NewClientBuilder().WithScheme(immutableTestScheme(t)).WithObjects(dep).Build()
			checker := upgrade.New("3.0", "3-0", 2, "main", 2, "", nil, cl, name.Namespace, zap.NewNop(), time.Hour)
			r := &Reconciler{client: cl, checker: checker, operatorNS: name.Namespace, log: zap.NewNop(), versionLock: "3.0"}
			wait, err := r.selfUpgrade(context.Background())
			if wait != tt.waiting || (err != nil) != tt.block {
				t.Fatalf("waiting=%v err=%v", wait, err)
			}
			var now appsv1.Deployment
			if err := cl.Get(context.Background(), name, &now); err != nil {
				t.Fatal(err)
			}
			if tt.block && now.Spec.Template.Spec.Containers[0].Image != tt.image {
				t.Fatal("blocked replacement changed the operator")
			}
		})
	}
}

func TestRefusePendingRollbackAcrossLines(t *testing.T) {
	stale := time.Now().Add(-StalePendingReleaseAge - time.Minute)
	prior := completedRevision(1, stale)
	prior.Chart.Metadata.AppVersion = "2-8"
	latest := releaseRevision(2, helmrelease.StatusPendingUpgrade, stale)
	latest.Chart.Metadata.AppVersion = "3-0"
	cfg := stalePendingReleaseStorage(t, prior, latest)
	if recovered, err := recoverStalePendingRelease(cfg, latest, zap.NewNop()); err == nil || recovered {
		t.Fatalf("cross-line rollback: recovered=%v error=%v", recovered, err)
	}
}
