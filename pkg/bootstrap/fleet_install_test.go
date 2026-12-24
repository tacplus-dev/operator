// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestFreshFleetCollisionGuard(t *testing.T) {
	const rendered = `apiVersion: v1
kind: Service
metadata:
  namespace: tac-prod
  name: gateway-edge
  annotations:
    cloud.google.com/neg: '{"exposed_ports":{"443":{"name":"prod-gateway"}}}'
spec:
  type: ClusterIP
  ports:
  - name: https
    port: 443
    targetPort: 8443
  selector:
    tacplus.dev/edge: gateway
`
	for _, scenario := range []string{"preserve", "fresh", "missing", "unexpected", "wrong-owner", "wrong-uid", "wrong-port", "wrong-selector", "wrong-neg", "deleting", "render-lb", "render-external", "render-udp", "render-annotation", "live-annotation", "second-neg", "other-lb", "ingress", "Role", "RoleBinding", "foreign-namespace", "other-object", "lost-fence"} {
		t.Run(scenario, func(t *testing.T) {
			svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "gateway-edge", Namespace: "tac-prod", UID: "preserved", Labels: map[string]string{"app.kubernetes.io/managed-by": "Helm"}, Annotations: map[string]string{"meta.helm.sh/release-name": "schematic", "meta.helm.sh/release-namespace": "tac-prod", "cloud.google.com/neg": `{"exposed_ports":{"443":{"name":"prod-gateway"}}}`}}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, ClusterIP: "192.0.2.1", Selector: map[string]string{"tacplus.dev/edge": "gateway"}, Ports: []corev1.ServicePort{{Name: "https", Protocol: corev1.ProtocolTCP, Port: 443, TargetPort: intstr.FromInt32(8443)}}}}
			guard := freshGuard{ctx: t.Context(), namespace: "tac-prod", edgeUID: "preserved", check: func() error { return nil }}
			in := rendered
			b := fake.NewClientBuilder()
			switch scenario {
			case "unexpected", "fresh":
				guard.edgeUID = ""
			case "wrong-owner":
				svc.Annotations["meta.helm.sh/release-name"] = "other"
			case "wrong-uid":
				svc.UID = "replacement"
			case "wrong-port":
				svc.Spec.Ports[0].TargetPort = intstr.FromInt32(80)
			case "wrong-selector":
				svc.Spec.Selector["other"] = "label"
			case "wrong-neg":
				svc.Annotations["cloud.google.com/neg"] = "{}"
			case "deleting":
				now := metav1.Now()
				svc.DeletionTimestamp = &now
				svc.Finalizers = []string{"test.invalid/protect"}
			case "render-lb":
				in = strings.Replace(in, "type: ClusterIP", "type: LoadBalancer", 1)
			case "render-external":
				in = strings.Replace(in, "type: ClusterIP", "type: ClusterIP\n  externalIPs: [192.0.2.2]", 1)
			case "render-udp":
				in = strings.Replace(in, "port: 443", "port: 443\n    protocol: UDP", 1)
			case "render-annotation":
				in = strings.Replace(in, "annotations:", "annotations:\n    other: extra", 1)
			case "live-annotation":
				svc.Annotations["other"] = "extra"
			case "second-neg":
				in += "---\n" + strings.Replace(rendered, "gateway-edge", "extra", 1)
			case "other-lb":
				in += "---\napiVersion: v1\nkind: Service\nmetadata: {name: extra, namespace: tac-prod}\nspec: {type: LoadBalancer}\n"
			case "ingress":
				in += "---\napiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata: {name: extra, namespace: tac-prod}\n"
			case "Role", "RoleBinding":
				in += "---\napiVersion: rbac.authorization.k8s.io/v1\nkind: " + scenario + "\nmetadata: {name: coop-pigeons, namespace: tac-prod}\n"
			case "foreign-namespace":
				in = strings.Replace(in, "tac-prod", "tac-other", 1)
			case "other-object":
				in += "---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: old, namespace: tac-prod}\n"
				b.WithObjects(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "tac-prod", Name: "old"}})
			case "lost-fence":
				guard.check = func() error { return errors.New("lost") }
			}
			if scenario != "missing" && scenario != "fresh" {
				b.WithObjects(svc)
			}
			guard.reader = b.Build()
			out, err := guard.Run(bytes.NewBufferString(in))
			if scenario == "preserve" || scenario == "fresh" {
				if err != nil || out.String() != in {
					t.Fatalf("unexpected change or refusal: %v", err)
				}
			} else if err == nil {
				t.Fatal("accepted ambiguous handoff")
			}
		})
	}
}

func TestFleetTransportLostAuthority(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	guard := &fleetTransport{ctx: ctx, fence: func(context.Context) error { return errors.New("lost") }}
	// A refused request must never reach the underlying transport.
	if _, err := guard.RoundTrip(&http.Request{Method: http.MethodPost}); err == nil {
		t.Fatal("unfenced write")
	}
	cancel()
	if _, err := guard.RoundTrip(&http.Request{Method: http.MethodGet}); err == nil {
		t.Fatal("cancelled read")
	}
}
