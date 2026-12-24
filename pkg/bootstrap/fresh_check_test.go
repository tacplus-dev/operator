// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	metafake "k8s.io/client-go/metadata/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// keyRecorder notes every object the render guard looks up.
type keyRecorder struct {
	client.Reader
	keys []string
}

func (r *keyRecorder) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.keys = append(r.keys, obj.GetObjectKind().GroupVersionKind().Kind+"/"+key.Name)
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestCheckFreshFleet(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	want := fixtureReceipt()
	want.namespace = "tac-prod"
	uc, err := ParseUniConfig(stagedInstallerFixture(t, want, ""))
	if err != nil {
		t.Fatal(err)
	}
	uc.Services["kernel"] = "cluster_id: " + want.cluster + "\n"
	op, err := UniConfigOperator(uc)
	if err != nil {
		t.Fatal(err)
	}
	source := mustUniConfigYAML(t, uc)
	uc.Services["kernel"] += "installation:\n  installation_id: " + want.installation + "\n  volume_id: " + want.volumeUID + "\n"
	bound := mustUniConfigYAML(t, uc)
	target := FreshFleetTarget{ProjectID: "1", PipelineID: "2", ClusterID: want.cluster, ClusterUID: "physical", InstallationID: want.installation,
		Namespace: want.namespace, NamespaceUID: want.namespaceUID, OwnerNamespace: "owner", OwnerNamespaceUID: "owner-id",
		StorageClass: "zonal", StorageClassUID: "sc", Driver: want.driver, DriverUID: "csi-id"}

	// What the install would render: the guard's lookups, the edge and the service inputs.
	probe := &keyRecorder{Reader: crfake.NewClientBuilder().Build()}
	r := target.install().target
	r.volumeUID = checkVolumeID
	a := target.install()
	a.client = fake.NewClientset()
	ucCopy, kernel, err := a.unboundSource(source)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := bindKernel(ucCopy, kernel, r)
	if err != nil {
		t.Fatal(err)
	}
	guard := &freshGuard{ctx: t.Context(), namespace: want.namespace, reader: probe, check: func() error { return nil }}
	staged, _, err := a.previewFleet(t.Context(), r, doc, guard)
	if err != nil || guard.edge == nil || len(probe.keys) == 0 || len(staged.secrets) == 0 {
		t.Fatalf("fixture render: %v", err)
	}
	var input string
	for name := range staged.secrets {
		input = name
	}
	i := slices.IndexFunc(probe.keys, func(k string) bool { return strings.HasPrefix(k, "ConfigMap/") })
	if i < 0 {
		t.Fatalf("no rendered ConfigMap in %v", probe.keys)
	}
	rendered := strings.TrimPrefix(probe.keys[i], "ConfigMap/")
	// The check renders with a placeholder volume UID: the install, with the
	// real one, must look up the same objects and service inputs.
	r.volumeUID = want.volumeUID
	ucReal, kernelReal, err := a.unboundSource(source)
	if err != nil {
		t.Fatal(err)
	}
	boundReal, err := bindKernel(ucReal, kernelReal, r)
	if err != nil {
		t.Fatal(err)
	}
	probeReal := &keyRecorder{Reader: crfake.NewClientBuilder().Build()}
	stagedReal, _, err := a.previewFleet(t.Context(), r, boundReal, &freshGuard{ctx: t.Context(), namespace: want.namespace, reader: probeReal, check: func() error { return nil }})
	if err != nil || !slices.Equal(slices.Sorted(slices.Values(probe.keys)), slices.Sorted(slices.Values(probeReal.keys))) ||
		!slices.Equal(slices.Sorted(maps.Keys(staged.secrets)), slices.Sorted(maps.Keys(stagedReal.secrets))) {
		t.Fatalf("object names depend on the volume UID: %v", err)
	}
	for _, render := range []freshRelease{staged, stagedReal} {
		if got := fleetKernelConfig(t, render.values).GetTenantNamespaceDeployment(); got == "" || got != op.GetDeployment() {
			t.Fatalf("Kernel namespace deployment %q, want %q", got, op.GetDeployment())
		}
	}
	// Secret material that must never appear in a diagnostic.
	var private []string
	secrets := uc.GetSecrets()
	for _, v := range []string{secrets.GetCrypto(), secrets.GetOauthAppleSigninKeyP8(), secrets.GetMailboxGmailServiceAccountJson()} {
		for _, line := range strings.Split(v, "\n") {
			if len(strings.TrimSpace(line)) >= 16 {
				private = append(private, strings.TrimSpace(line))
			}
		}
	}
	if len(private) == 0 {
		t.Fatal("fixture has no service secret values")
	}

	byName := func(name string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: name}}
	}
	for _, scenario := range []string{"ready", "preserved", "cluster-webhook", "other-namespace-policy", "unselected-policy",
		"edge-unlabelled", "edge-uid", "edge-missing", "rendered-object", "service-input", "receipt", "marker", "helm-release", "pod",
		"namespace-uid", "owner-uid", "cluster-uid", "class-uid", "driver-uid", "policy", "policy-binding", "webhook", "mutating-webhook",
		"mutating-policy-binding", "webhook-expression", "bound-source", "no-deadline", "list-error", "mutating-not-served", "mutating-beta-only"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if scenario == "no-deadline" {
				ctx = t.Context()
			}
			ns := func(name, uid string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid), Labels: map[string]string{corev1.LabelMetadataName: name}},
					Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}}
			}
			class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "zonal", UID: "sc"}, Provisioner: want.driver,
				VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer), ReclaimPolicy: ptr.To(corev1.PersistentVolumeReclaimDelete)}
			driver := &storagev1.CSIDriver{ObjectMeta: metav1.ObjectMeta{Name: want.driver, UID: "csi-id"},
				Spec: storagev1.CSIDriverSpec{AttachRequired: ptr.To(true), FSGroupPolicy: ptr.To(storagev1.FileFSGroupPolicy)}}
			objs := []runtime.Object{ns("kube-system", "physical"), ns("owner", "owner-id"), ns(want.namespace, want.namespaceUID), class, driver,
				// A provider's cluster-wide webhook selects every namespace but kube-system.
				&admissionv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "provider"}, Webhooks: []admissionv1.ValidatingWebhook{{Name: "all.provider.example",
					NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: corev1.LabelMetadataName, Operator: metav1.LabelSelectorOpNotIn, Values: []string{"kube-system"}}}}}}},
			}
			p := target
			live := map[string]client.Object{}
			edge := guard.edge.DeepCopy()
			edge.UID, edge.Spec.ClusterIP = "edge-uid", "192.0.2.1"
			edge.Labels = map[string]string{"app.kubernetes.io/managed-by": "Helm"}
			edge.Annotations["meta.helm.sh/release-name"], edge.Annotations["meta.helm.sh/release-namespace"] = "schematic", want.namespace
			switch scenario {
			case "preserved", "edge-unlabelled", "edge-uid":
				p.PreservedEdgeUID = "edge-uid"
				live["edge"] = edge
				if scenario == "edge-unlabelled" {
					edge.Labels = nil
				}
				if scenario == "edge-uid" {
					p.PreservedEdgeUID = "replaced"
				}
			case "edge-missing":
				p.PreservedEdgeUID = "edge-uid"
			case "other-namespace-policy":
				objs = append(objs, &admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "other"},
					Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{MatchResources: &admissionv1.MatchResources{NamespaceSelector: byName("tac-other")}}})
			case "unselected-policy":
				objs = append(objs, &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "everywhere"}})
			case "rendered-object":
				live["object"] = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: rendered, Namespace: want.namespace}}
			case "service-input":
				objs = append(objs, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: input, Namespace: want.namespace}})
			case "receipt":
				objs = append(objs, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cloudReceiptName, Namespace: "owner"}})
			case "marker":
				objs = append(objs, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kernel-installation", Namespace: want.namespace}})
			case "pod":
				objs = append(objs, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: want.namespace}})
			case "namespace-uid":
				p.NamespaceUID = "other"
			case "owner-uid":
				p.OwnerNamespaceUID = "other"
			case "cluster-uid":
				p.ClusterUID = "other"
			case "class-uid":
				p.StorageClassUID = "other"
			case "driver-uid":
				p.DriverUID = "other"
			case "policy":
				objs = append(objs, &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "setup"},
					Spec: admissionv1.ValidatingAdmissionPolicySpec{MatchConstraints: &admissionv1.MatchResources{NamespaceSelector: byName(want.namespace)}}})
			case "policy-binding":
				objs = append(objs, &admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "setup"},
					Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{MatchResources: &admissionv1.MatchResources{NamespaceSelector: byName(want.namespace)}}})
			case "webhook":
				objs = append(objs, &admissionv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "leftover"},
					Webhooks: []admissionv1.ValidatingWebhook{{Name: "fleet.example", NamespaceSelector: byName(want.namespace)}}})
			case "mutating-webhook":
				objs = append(objs, &admissionv1.MutatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "leftover"},
					Webhooks: []admissionv1.MutatingWebhook{{Name: "fleet.example", NamespaceSelector: byName(want.namespace)}}})
			case "mutating-policy-binding":
				objs = append(objs, &admissionv1.MutatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: "leftover"},
					Spec: admissionv1.MutatingAdmissionPolicyBindingSpec{MatchResources: &admissionv1.MatchResources{NamespaceSelector: byName(want.namespace)}}})
			case "webhook-expression":
				objs = append(objs, &admissionv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "leftover"},
					Webhooks: []admissionv1.ValidatingWebhook{{Name: "fleet.example", NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
						{Key: corev1.LabelMetadataName, Operator: metav1.LabelSelectorOpIn, Values: []string{want.namespace}}}}}}})
			}
			cl := fake.NewClientset(objs...)
			if scenario == "mutating-not-served" || scenario == "mutating-beta-only" {
				cl.PrependReactor("list", "mutatingadmissionpolicies", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewNotFound(admissionv1.Resource("mutatingadmissionpolicies"), "")
				})
				cl.Resources = []*metav1.APIResourceList{{GroupVersion: "admissionregistration.k8s.io/v1", APIResources: []metav1.APIResource{{Name: "validatingadmissionpolicies"}}}}
				if scenario == "mutating-beta-only" {
					cl.Resources = append(cl.Resources, &metav1.APIResourceList{GroupVersion: "admissionregistration.k8s.io/v1beta1", APIResources: []metav1.APIResource{{Name: "mutatingadmissionpolicies"}}})
				}
			}
			if scenario == "list-error" {
				cl.PrependReactor("list", "validatingwebhookconfigurations", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(admissionv1.Resource("validatingwebhookconfigurations"), "", errors.New("private-reason"))
				})
			}
			b := crfake.NewClientBuilder()
			for _, o := range live {
				b.WithObjects(o)
			}
			meta := metafake.NewSimpleMetadataClient(metafake.NewTestScheme())
			meta.PrependReactor("list", "*", func(ac ktesting.Action) (bool, runtime.Object, error) {
				list := &metav1.List{}
				if scenario == "helm-release" && ac.GetResource().Resource == "secrets" {
					list.Items = []runtime.RawExtension{{Object: &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "sh.helm.release.v1.schematic-operator.v1", Labels: map[string]string{"owner": "helm", "name": "schematic-operator"}}}}}
				}
				return true, list, nil
			})
			in := source
			if scenario == "bound-source" {
				in = bound
			}
			err := CheckFreshFleet(ctx, cl, meta, b.Build(), in, p)
			pass := map[string]bool{"ready": true, "preserved": true, "cluster-webhook": true, "other-namespace-policy": true, "unselected-policy": true, "mutating-not-served": true}
			if (err == nil) != pass[scenario] {
				t.Fatalf("unexpected check result: %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "private-reason") {
				t.Fatalf("leaked server detail: %v", err)
			}
			for _, v := range private {
				if err != nil && strings.Contains(err.Error(), v) {
					t.Fatal("a diagnostic quotes service secret material")
				}
			}
			if scenario == "rendered-object" && !strings.Contains(err.Error(), "ConfigMap/"+rendered) ||
				scenario == "service-input" && !strings.Contains(err.Error(), "Secret/"+input) {
				t.Fatalf("check does not name the collision: %v", err)
			}
			for _, ac := range append(cl.Actions(), meta.Actions()...) {
				if ac.GetVerb() != "get" && ac.GetVerb() != "list" {
					t.Fatalf("check sent %s %s", ac.GetVerb(), ac.GetResource().Resource)
				}
			}
		})
	}
}
