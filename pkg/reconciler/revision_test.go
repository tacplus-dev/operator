package reconciler

import (
	"context"
	"fmt"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestLiveRevision(t *testing.T) {
	const manifest = `apiVersion: apps/v1
kind: %s
metadata:
  name: app
spec:
  replicas: 1
  template:
    metadata:
      annotations:
        config-hash: next
    spec:
      containers:
      - name: app
        image: repo/app:v3.0.2
        readinessProbe:
          tcpSocket:
            port: 8080
`
	for _, kind := range []string{"Deployment", "StatefulSet"} {
		for _, change := range []string{"ready", "restart annotation", "old generation", "old image", "old config", "old replica", "unavailable", "stale revision", "wrong owner", "missing"} {
			if change == "stale revision" && kind == "Deployment" {
				continue
			}
			t.Run(kind+"/"+change, func(t *testing.T) {
				builder := fake.NewClientBuilder().WithScheme(immutableTestScheme(t))
				meta := metav1.ObjectMeta{Name: "app", Namespace: "platform", Generation: 2, Annotations: map[string]string{helmReleaseNameAnnotation: releaseName, helmReleaseNamespaceAnnotation: "platform"}}
				tmpl := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"config-hash": "next"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "repo/app:v3.0.2"}}}}
				tmpl.Spec.Containers[0].ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt(8080)}}, PeriodSeconds: 10, TimeoutSeconds: 1, SuccessThreshold: 1, FailureThreshold: 3}
				var observed int64 = 2
				var one, updated, available int32 = 1, 1, 1
				current := "next"
				switch change {
				case "restart annotation":
					tmpl.Annotations["kubectl.kubernetes.io/restartedAt"] = "2026-01-02T03:04:05Z"
				case "old generation":
					observed = 1
				case "old image":
					tmpl.Spec.Containers[0].Image = "repo/app:v3.0.1"
				case "old config":
					tmpl.Annotations["config-hash"] = "prior"
				case "old replica":
					updated = 0
				case "unavailable":
					available = 0
				case "stale revision":
					current = "prior"
				case "wrong owner":
					meta.Annotations[helmReleaseNameAnnotation] = "other"
				}
				if change != "missing" {
					if kind == "Deployment" {
						builder.WithObjects(&appsv1.Deployment{ObjectMeta: meta, Spec: appsv1.DeploymentSpec{Replicas: &one, Template: tmpl}, Status: appsv1.DeploymentStatus{ObservedGeneration: observed, Replicas: 1, UpdatedReplicas: updated, ReadyReplicas: 1, AvailableReplicas: available}})
					} else {
						builder.WithObjects(&appsv1.StatefulSet{ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{Replicas: &one, Template: tmpl}, Status: appsv1.StatefulSetStatus{ObservedGeneration: observed, CurrentRevision: current, UpdateRevision: "next", Replicas: 1, UpdatedReplicas: updated, ReadyReplicas: 1, AvailableReplicas: available}})
					}
				}
				r := &Reconciler{apiReader: builder.Build()}
				err := r.checkRevision(context.Background(), "platform", fmt.Sprintf(manifest, kind))
				if (err == nil) != (change == "ready" || change == "restart annotation") {
					t.Fatalf("revision check: %v", err)
				}
			})
		}
	}
}
