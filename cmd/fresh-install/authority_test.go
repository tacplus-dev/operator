// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/tacplus-dev/operator/internal/retention"
)

// memStore keeps objects in memory with GCS's create-only and generation semantics.
type memStore struct {
	objects map[retention.Object][]byte
	writes  int
}

func (s *memStore) Create(_ context.Context, o retention.Object, data []byte) error {
	s.writes++
	if _, ok := s.objects[o]; ok {
		return errors.New("precondition failed")
	}
	if s.objects == nil {
		s.objects = map[retention.Object][]byte{}
	}
	s.objects[o] = bytes.Clone(data)
	return nil
}

func (s *memStore) Generation(_ context.Context, o retention.Object) (int64, error) {
	if _, ok := s.objects[o]; !ok {
		return 0, retention.ErrNotExist
	}
	return 7, nil
}

func (s *memStore) Read(_ context.Context, o retention.Object, generation int64) ([]byte, error) {
	data, ok := s.objects[o]
	if !ok || generation != 7 {
		return nil, retention.ErrNotExist
	}
	return bytes.Clone(data), nil
}

func (s *memStore) Writable(context.Context, string) error { return nil }

const (
	receiptUID = "5d1b7a52-9c43-4c8e-8f0e-3a3f0f6f2b11"
	docSHA     = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	claimUID   = "7a3e9c11-2b4d-4e6f-8a1b-3c5d7e9f1a2b"
	volumeUID  = "8b4fad22-3c5e-4f70-9b2c-4d6e8f0a2b3c"
	markerUID  = "9c50be33-4d6f-4081-8c3d-5e7f9a1b3c4d"
)

func testPins(t *testing.T) pins {
	t.Helper()
	p, err := parsePins([]byte(validPins), jobEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// established returns the cluster state the installer leaves just before Helm.
func established(p pins) (receipt, marker *corev1.ConfigMap, claim *corev1.PersistentVolumeClaim, pv *corev1.PersistentVolume) {
	claim = &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-kernel-0", Namespace: p.Namespace, UID: claimUID},
		Spec:   corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod}, StorageClassName: ptr.To(p.StorageClass), VolumeName: "pvc-" + claimUID},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}}
	pv = &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-" + claimUID, UID: volumeUID},
		Spec: corev1.PersistentVolumeSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod}, StorageClassName: p.StorageClass,
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete, ClaimRef: &corev1.ObjectReference{Name: "data-kernel-0", Namespace: p.Namespace, UID: claimUID},
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: p.Driver, VolumeHandle: "projects/p/zones/z/disks/d"}}},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound}}
	marker = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kernel-installation", Namespace: p.Namespace, UID: markerUID},
		Data: map[string]string{"marker.json": `{"version":1,"phase":"established","installation_id":"` + p.InstallationID + `","volume_id":"` + volumeUID + `"}`}}
	receipt = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kernel-installation-receipt", Namespace: p.OwnerNamespace, UID: receiptUID}, Immutable: ptr.To(true),
		Data: map[string]string{
			"version": "1", "purpose": "disposable", "project_id": p.ProjectID, "pipeline_id": p.PipelineID,
			"cluster_uid": p.KubeSystemUID, "owner_namespace_uid": p.OwnerNamespaceUID, "namespace": p.Namespace, "namespace_uid": p.NamespaceUID,
			"installation_id": p.InstallationID, "claim_name": "data-kernel-0", "claim_uid": claimUID,
			"volume_name": pv.Name, "volume_uid": volumeUID, "storage_class": p.StorageClass, "driver": p.Driver,
			"handle": "projects/p/zones/z/disks/d", "marker_uid": markerUID, "config_sha256": docSHA,
		}}
	return receipt, marker, claim, pv
}

func helmRecord(kind, release string, ns string) runtime.Object {
	m := metav1.ObjectMeta{Name: "sh.helm.release.v1." + release + ".v1", Namespace: ns, Labels: map[string]string{"owner": "helm", "name": release}}
	if kind == "configmap" {
		return &corev1.ConfigMap{ObjectMeta: m}
	}
	return &corev1.Secret{ObjectMeta: m}
}

func TestFence(t *testing.T) {
	p := testPins(t)
	for _, scenario := range []string{"schematic", "operator-secret", "operator-configmap", "deadline", "job-deadline", "cancelled", "unbounded", "list-error"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cl := fake.NewClientset()
			var log bytes.Buffer
			a := newAuthority(p, cl, retention.Target{}, &log)
			if err := a.Fence(ctx); err != nil {
				t.Fatalf("fence refused an empty namespace: %v", err)
			}
			switch scenario {
			case "schematic":
				// The installer's own first Helm write creates this release.
				if err := cl.Tracker().Add(helmRecord("secret", "schematic", p.Namespace)); err != nil {
					t.Fatal(err)
				}
			case "operator-secret", "operator-configmap":
				kind := "secret"
				if scenario == "operator-configmap" {
					kind = "configmap"
				}
				if err := cl.Tracker().Add(helmRecord(kind, "schematic-operator", p.Namespace)); err != nil {
					t.Fatal(err)
				}
			case "deadline":
				var c context.CancelFunc
				ctx, c = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
				defer c()
			case "job-deadline":
				// A cleanup context outlives the run; it must not extend the job's authority.
				a.p.deadlineAt = time.Now().Add(-time.Second)
			case "cancelled":
				cancel()
			case "unbounded":
				ctx = context.Background()
			case "list-error":
				cl.PrependReactor("list", "secrets", func(ktesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("unavailable") })
			}
			err := a.Fence(ctx)
			if scenario == "schematic" {
				if err != nil {
					t.Fatalf("fence tripped on the installer's own release: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("fence held after losing authority")
			}
			// A lost fence stays lost.
			fresh, c := context.WithTimeout(t.Context(), time.Minute)
			defer c()
			cl.ClearActions()
			if a.Fence(fresh) == nil {
				t.Fatal("fence recovered after a refusal")
			}
			want := map[string]string{"operator-secret": "schematic-operator Helm history present", "operator-configmap": "schematic-operator Helm history present",
				"deadline": "job deadline passed", "job-deadline": "job deadline passed", "cancelled": "job deadline passed", "unbounded": "no job deadline", "list-error": "cannot list Helm release Secrets"}[scenario]
			if strings.Count(log.String(), "FAIL fence") != 1 || !strings.Contains(log.String(), "FAIL fence: "+want) {
				t.Fatalf("refusal not reported once: %q", log.String())
			}
		})
	}
	// Another namespace's operator release is not this installation's concern.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cl := fake.NewClientset(helmRecord("secret", "schematic-operator", "elsewhere"))
	if err := newAuthority(p, cl, retention.Target{}, io.Discard).Fence(ctx); err != nil {
		t.Fatalf("fence looked outside the namespace: %v", err)
	}
}

func TestRetainAuthority(t *testing.T) {
	p := testPins(t)
	for _, scenario := range []string{"ok", "mutable", "immutable-unset", "uid", "digest", "receipt-digest", "project", "pipeline", "namespace-uid", "owner-uid",
		"cluster-uid", "installation", "class", "driver", "claim-name", "extra-key", "missing-claim-uid", "missing-handle", "owner-ref", "binary", "deleting",
		"missing", "existing-record", "twice", "fence-lost", "failed-before"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			receipt, _, _, _ := established(p)
			store := &memStore{}
			uid, digest := receiptUID, docSHA
			objs := []runtime.Object{}
			switch scenario {
			case "mutable":
				receipt.Immutable = ptr.To(false)
			case "immutable-unset":
				receipt.Immutable = nil
			case "uid":
				uid = "6e2c8b63-ad54-4d9f-9f1f-4b4f1f7f3c22"
			case "digest":
				digest = "0" + docSHA[1:]
			case "receipt-digest":
				receipt.Data["config_sha256"] = "0" + docSHA[1:]
			case "project":
				receipt.Data["project_id"] = "1"
			case "pipeline":
				receipt.Data["pipeline_id"] = "1"
			case "namespace-uid":
				receipt.Data["namespace_uid"] = p.OwnerNamespaceUID
			case "owner-uid":
				receipt.Data["owner_namespace_uid"] = p.NamespaceUID
			case "cluster-uid":
				receipt.Data["cluster_uid"] = p.NamespaceUID
			case "installation":
				receipt.Data["installation_id"] = volumeUID
			case "class":
				receipt.Data["storage_class"] = "standard"
			case "driver":
				receipt.Data["driver"] = "other.csi"
			case "claim-name":
				receipt.Data["claim_name"] = "data-kernel-1"
			case "extra-key":
				receipt.Data["note"] = "x"
			case "missing-claim-uid":
				receipt.Data["claim_uid"] = ""
			case "missing-handle":
				delete(receipt.Data, "handle")
			case "owner-ref":
				receipt.OwnerReferences = []metav1.OwnerReference{{Name: "x", UID: "y"}}
			case "binary":
				receipt.BinaryData = map[string][]byte{"k": nil}
			case "deleting":
				receipt.DeletionTimestamp = ptr.To(metav1.Now())
				receipt.Finalizers = []string{"test.invalid/hold"}
			case "fence-lost":
				objs = append(objs, helmRecord("secret", "schematic-operator", p.Namespace))
			}
			if scenario != "missing" {
				objs = append(objs, receipt)
			}
			cl := fake.NewClientset(objs...)
			var log bytes.Buffer
			a := newAuthority(p, cl, p.retention(store), &log)
			if scenario == "existing-record" {
				o, err := p.retention(store).Location()
				if err != nil {
					t.Fatal(err)
				}
				store.objects = map[retention.Object][]byte{o: []byte("{}\n")}
			}
			if scenario == "failed-before" {
				_ = a.BeforeHelm(ctx, uid, digest)
			}
			err := a.Retain(ctx, uid, digest)
			if scenario == "twice" {
				if err != nil {
					t.Fatal(err)
				}
				err = a.Retain(ctx, uid, digest)
			}
			if (err == nil) != (scenario == "ok") {
				t.Fatalf("unexpected retain result: %v", err)
			}
			if scenario != "ok" && scenario != "twice" && scenario != "existing-record" && store.writes != 0 {
				t.Fatal("wrote a record for an unconfirmed receipt")
			}
			if scenario == "ok" && !strings.Contains(log.String(), "PASS retain receipt_uid="+receiptUID+" config_sha256="+docSHA+" record=gs://example-install-records/install-receipts/v1/tac-seatrials/") ||
				scenario != "ok" && scenario != "failed-before" && !strings.Contains(log.String(), "FAIL retain receipt_uid="+uid+": ") {
				t.Fatalf("retain not reported: %q", log.String())
			}
		})
	}
}

func TestBeforeHelm(t *testing.T) {
	p := testPins(t)
	for _, scenario := range []string{"ok", "receipt-uid", "receipt-mutable", "receipt-owner-ref", "receipt-binary", "receipt-claim-uid", "receipt-volume", "receipt-handle",
		"receipt-marker", "receipt-extra", "claim-missing", "claim-pending", "claim-rwo", "claim-class", "claim-source", "claim-source-ref", "claim-deleting", "claim-unbound-volume",
		"pv-missing", "pv-released", "pv-retain", "pv-class", "pv-rwo", "pv-claim-uid", "pv-claim-namespace", "pv-driver", "pv-readonly", "pv-handle", "pv-not-csi",
		"marker-missing", "marker-initializing", "marker-installation", "marker-volume", "marker-extra", "marker-owner-ref", "marker-binary",
		"record-missing", "record-changed", "other-uid", "other-digest", "not-retained", "twice", "fence-lost", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			receipt, marker, claim, pv := established(p)
			store := &memStore{}
			cl := fake.NewClientset(receipt)
			var log bytes.Buffer
			a := newAuthority(p, cl, p.retention(store), &log)
			if scenario != "not-retained" {
				if err := a.Retain(ctx, receiptUID, docSHA); err != nil {
					t.Fatal(err)
				}
			}
			uid, digest := receiptUID, docSHA
			switch scenario {
			case "receipt-uid":
				receipt.UID = "6e2c8b63-ad54-4d9f-9f1f-4b4f1f7f3c22"
			case "receipt-mutable":
				receipt.Immutable = nil
			case "receipt-owner-ref":
				receipt.OwnerReferences = []metav1.OwnerReference{{Name: "x", UID: "y"}}
			case "receipt-binary":
				receipt.BinaryData = map[string][]byte{"k": nil}
			case "receipt-claim-uid":
				receipt.Data["claim_uid"] = volumeUID
			case "receipt-volume":
				receipt.Data["volume_uid"] = claimUID
			case "receipt-handle":
				receipt.Data["handle"] = "other"
			case "receipt-marker":
				receipt.Data["marker_uid"] = claimUID
			case "receipt-extra":
				receipt.Data["note"] = "x"
			case "claim-missing":
				claim = nil
			case "claim-pending":
				claim.Status.Phase = corev1.ClaimPending
			case "claim-rwo":
				claim.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
			case "claim-class":
				claim.Spec.StorageClassName = ptr.To("standard")
			case "claim-source":
				claim.Spec.DataSource = &corev1.TypedLocalObjectReference{Kind: "VolumeSnapshot", Name: "old"}
			case "claim-source-ref":
				claim.Spec.DataSourceRef = &corev1.TypedObjectReference{Kind: "VolumeSnapshot", Name: "old"}
			case "claim-deleting":
				claim.DeletionTimestamp = ptr.To(metav1.Now())
				claim.Finalizers = []string{"kubernetes.io/pvc-protection"}
			case "claim-unbound-volume":
				claim.Spec.VolumeName = ""
			case "pv-missing":
				pv = nil
			case "pv-released":
				pv.Status.Phase = corev1.VolumeReleased
			case "pv-retain":
				pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
			case "pv-class":
				pv.Spec.StorageClassName = "standard"
			case "pv-rwo":
				pv.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
			case "pv-claim-uid":
				pv.Spec.ClaimRef.UID = types.UID(volumeUID)
			case "pv-claim-namespace":
				pv.Spec.ClaimRef.Namespace = "other"
			case "pv-driver":
				pv.Spec.CSI.Driver = "other.csi"
			case "pv-readonly":
				pv.Spec.CSI.ReadOnly = true
			case "pv-handle":
				pv.Spec.CSI.VolumeHandle = ""
			case "pv-not-csi":
				pv.Spec.CSI = nil
				pv.Spec.HostPath = &corev1.HostPathVolumeSource{Path: "/data"}
			case "marker-missing":
				marker = nil
			case "marker-initializing":
				marker.Data["marker.json"] = `{"version":1,"phase":"initializing","installation_id":"` + p.InstallationID + `","volume_id":"` + volumeUID + `"}`
			case "marker-installation":
				marker.Data["marker.json"] = `{"version":1,"phase":"established","installation_id":"` + claimUID + `","volume_id":"` + volumeUID + `"}`
			case "marker-volume":
				marker.Data["marker.json"] = `{"version":1,"phase":"established","installation_id":"` + p.InstallationID + `","volume_id":"` + claimUID + `"}`
			case "marker-extra":
				marker.Data["other"] = "x"
			case "marker-owner-ref":
				marker.OwnerReferences = []metav1.OwnerReference{{Name: "x", UID: "y"}}
			case "marker-binary":
				marker.BinaryData = map[string][]byte{"k": nil}
			case "record-missing":
				store.objects = nil
			case "record-changed":
				for o := range store.objects {
					store.objects[o] = []byte("{}\n")
				}
			case "other-uid":
				uid = "6e2c8b63-ad54-4d9f-9f1f-4b4f1f7f3c22"
			case "other-digest":
				digest = "0" + docSHA[1:]
			}
			// The receipt is immutable in a real cluster; replace it to model a change.
			if err := cl.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("configmaps"), p.OwnerNamespace, receipt.Name); err != nil {
				t.Fatal(err)
			}
			add := []runtime.Object{receipt}
			if claim != nil {
				add = append(add, claim)
			}
			if pv != nil {
				add = append(add, pv)
			}
			if marker != nil {
				add = append(add, marker)
			}
			if scenario == "fence-lost" {
				add = append(add, helmRecord("secret", "schematic-operator", p.Namespace))
			}
			for _, o := range add {
				if err := cl.Tracker().Add(o); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "expired" {
				cancel()
			}
			err := a.BeforeHelm(ctx, uid, digest)
			if scenario == "twice" {
				if err != nil {
					t.Fatal(err)
				}
				err = a.BeforeHelm(ctx, uid, digest)
			}
			if (err == nil) != (scenario == "ok") {
				t.Fatalf("unexpected BeforeHelm result: %v", err)
			}
			if scenario == "ok" && !strings.HasSuffix(log.String(), "PASS before-helm receipt_uid="+receiptUID+"\n") ||
				scenario != "ok" && strings.Count(log.String(), "FAIL before-helm receipt_uid=") != 1 {
				t.Fatalf("BeforeHelm not reported once: %q", log.String())
			}
			if scenario != "ok" && scenario != "twice" {
				// Every refusal is final for this installation.
				fresh, c := context.WithTimeout(t.Context(), time.Minute)
				defer c()
				if a.Fence(fresh) == nil {
					t.Fatal("authority survived a refused BeforeHelm")
				}
			}
		})
	}
}
