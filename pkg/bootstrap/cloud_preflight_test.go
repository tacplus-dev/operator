// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"errors"
	"io"
	"strings"
	"testing"

	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	metafake "k8s.io/client-go/metadata/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func TestInstallPreflight(t *testing.T) {
	for _, scenario := range []string{"ready", "ready-fstype", "unconfirmed-fstype", "unknown-group", "combined", "owner-uid", "namespace-uid", "cluster-uid", "class-uid", "driver-uid", "group-none", "wrong-owner", "pod", "attachment-denied", "logs-denied", "receipt-denied", "review-error", "receipt", "marker", "pvc", "scaled-down-controller", "helm", "inspection-error"} {
		t.Run(scenario, func(t *testing.T) {
			ns := func(name string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-id")}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}}
			}
			class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "zonal", UID: "class"}, Provisioner: "example.csi", VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer), ReclaimPolicy: ptr.To(corev1.PersistentVolumeReclaimDelete)}
			driver := &storagev1.CSIDriver{ObjectMeta: metav1.ObjectMeta{Name: class.Provisioner, UID: "driver"}, Spec: storagev1.CSIDriverSpec{AttachRequired: ptr.To(true), FSGroupPolicy: ptr.To(storagev1.FileFSGroupPolicy)}}
			switch scenario {
			case "ready-fstype", "unconfirmed-fstype":
				driver.Spec.FSGroupPolicy = ptr.To(storagev1.ReadWriteOnceWithFSTypeFSGroupPolicy)
				if scenario == "ready-fstype" {
					class.Parameters = map[string]string{"csi.storage.k8s.io/fstype": "ext4"}
				}
			case "unknown-group":
				driver.Spec.FSGroupPolicy = nil
			case "group-none":
				driver.Spec.FSGroupPolicy = ptr.To(storagev1.NoneFSGroupPolicy)
			}
			cl := fake.NewClientset(ns("kube-system"), ns("fleet"), ns("owner"), class, driver)
			a := cloudInstall{client: cl, clusterUID: "kube-system-id", owner: "owner", ownerUID: "owner-id", class: class.Name, classUID: "class", driverUID: "driver", target: kernelReceipt{driver: driver.Name, namespace: "fleet", namespaceUID: "fleet-id"}}
			switch scenario {
			case "owner-uid":
				a.ownerUID = "other"
			case "namespace-uid":
				a.target.namespaceUID = "other"
			case "cluster-uid":
				a.clusterUID = "other"
			case "class-uid":
				a.classUID = "other"
			case "driver-uid":
				a.driverUID = "other"
			case "wrong-owner":
				a.owner = "fleet"
				a.ownerUID = "fleet-id"
			case "pod", "combined":
				if err := cl.Tracker().Add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: "fleet"}}); err != nil {
					t.Fatal(err)
				}
			case "receipt", "marker":
				m := metav1.ObjectMeta{Name: "kernel-installation", Namespace: "fleet"}
				if scenario == "receipt" {
					m.Name, m.Namespace = cloudReceiptName, "owner"
				}
				if err := cl.Tracker().Add(&corev1.ConfigMap{ObjectMeta: m}); err != nil {
					t.Fatal(err)
				}
			}
			cl.PrependReactor("create", "selfsubjectaccessreviews", func(ac ktesting.Action) (bool, runtime.Object, error) {
				r := ac.(ktesting.CreateAction).GetObject().(*authv1.SelfSubjectAccessReview)
				q := r.Spec.ResourceAttributes
				r.Status.Allowed = true
				switch scenario {
				case "attachment-denied":
					r.Status.Allowed = !(q.Group == "storage.k8s.io" && q.Resource == "volumeattachments" && q.Verb == "list" && q.Namespace == "")
				case "logs-denied", "combined":
					r.Status.Allowed = !(q.Resource == "pods" && q.Subresource == "log" && q.Namespace == "fleet" && q.Verb == "get")
				case "receipt-denied":
					r.Status.Allowed = !(q.Resource == "configmaps" && q.Namespace == "owner" && q.Verb == "create")
				case "review-error":
					r.Status.EvaluationError = "private-reason"
				}
				return true, r, nil
			})
			meta := metafake.NewSimpleMetadataClient(metafake.NewTestScheme())
			meta.PrependReactor("list", "*", func(ac ktesting.Action) (bool, runtime.Object, error) {
				if ac.GetNamespace() != "fleet" {
					t.Fatal("unexpected namespace")
				}
				if scenario == "inspection-error" {
					return true, nil, errors.New("private-reason")
				}
				resource := ac.GetResource().Resource
				list := &metav1.List{}
				if (scenario == "helm" || scenario == "combined") && resource == "secrets" || scenario == "scaled-down-controller" && resource == "deployments" || scenario == "pvc" && resource == "persistentvolumeclaims" {
					m := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Labels: map[string]string{"owner": "helm"}}}
					list.Items = []runtime.RawExtension{{Object: m}}
				}
				return true, list, nil
			})
			err := a.preflight(t.Context(), meta)
			if scenario == "combined" && (err == nil || !strings.Contains(err.Error(), "stopped") || !strings.Contains(err.Error(), "Helm") || !strings.Contains(err.Error(), "pods/log")) {
				t.Fatalf("incomplete diagnostics %v", err)
			}
			if (err == nil) != (scenario == "ready" || scenario == "ready-fstype") || err != nil && strings.Contains(err.Error(), "private-reason") {
				t.Fatalf("unexpected preflight result: %v", err)
			}
			for _, ac := range append(cl.Actions(), meta.Actions()...) {
				if ac.GetVerb() != "get" && ac.GetVerb() != "list" && !(ac.GetVerb() == "create" && ac.GetResource().Resource == "selfsubjectaccessreviews") {
					t.Fatalf("unexpected write: %v", ac.GetVerb())
				}
			}
		})
	}
}

func TestInstallPreflightCommand(t *testing.T) {
	cmd := newInstallPreflight()
	cmd.SetArgs([]string{})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "explicit protected") {
		t.Fatalf("expected explicit job credentials, got %v", err)
	}
}
