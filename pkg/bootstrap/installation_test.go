// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestFreshKernelInstallationWriter(t *testing.T) {
	const id = "0abca429-c61d-4139-9351-ea885cca634f"
	const volume = "fb761a21-0c83-4e60-b2f9-4bd856ca936f"
	ctx := t.Context()
	cl := fake.NewClientset()
	cl.PrependReactor("create", "configmaps", func(a ktesting.Action) (bool, runtime.Object, error) {
		m := a.(ktesting.CreateAction).GetObject().(*corev1.ConfigMap)
		m.UID = "issued-by-create"
		m.ResourceVersion = "1"
		return false, nil, nil
	})
	client := cl.CoreV1()
	claim, pv := installationBinding()
	for _, bad := range []string{"missing-csi", "mismatched-claim", "read-write-once", "restored", "terminating"} {
		t.Run(bad, func(t *testing.T) {
			a, b := claim.DeepCopy(), pv.DeepCopy()
			b.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: "example.csi", VolumeHandle: "disk"}
			switch bad {
			case "missing-csi":
				b.Spec.CSI = nil
			case "mismatched-claim":
				b.Spec.ClaimRef.UID = "other"
			case "read-write-once":
				b.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
			case "restored":
				a.Spec.DataSource = &corev1.TypedLocalObjectReference{Name: "backup"}
			case "terminating":
				ts := metav1.Now()
				a.DeletionTimestamp = &ts
			}
			c := fake.NewClientset(a, b).CoreV1()
			if _, err := initializeKernelMarker(ctx, c, "fleet", id, "new-claim"); err == nil {
				t.Fatal("initialized on an unsafe binding")
			}
		})
	}
	pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: "example.csi", VolumeHandle: "disk"}
	if _, err := client.PersistentVolumeClaims("fleet").Create(ctx, claim, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	write := func(id, uid string) error {
		_, err := initializeKernelMarker(ctx, client, "fleet", id, uid)
		return err
	}
	if write(id, "previous") == nil || write("bad", "new-claim") == nil {
		t.Fatal("adopted existing volume or invalid installation")
	}
	if markerUID, err := initializeKernelMarker(ctx, client, "fleet", id, "new-claim"); err != nil || markerUID != "issued-by-create" {
		t.Fatalf("expected marker Create UID, got %q %v", markerUID, err)
	}
	if write(id, "new-claim") == nil {
		t.Fatal("overwrote existing marker")
	}
	cm, err := client.ConfigMaps("fleet").Get(ctx, "kernel-installation", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(cm.OwnerReferences) != 0 || cm.Data["marker.json"] != `{"version":1,"phase":"initializing","installation_id":"`+id+`","volume_id":"`+volume+`"}` {
		t.Fatal("invalid installation marker")
	}
}

func installationBinding() (*corev1.PersistentVolumeClaim, *corev1.PersistentVolume) {
	const volume = "fb761a21-0c83-4e60-b2f9-4bd856ca936f"
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data-kernel-0", Namespace: "fleet", UID: "new-claim"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "disk", AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod}},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "disk", UID: volume},
		Spec:       corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Namespace: "fleet", Name: "data-kernel-0", UID: "new-claim"}, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod}},
		Status:     corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
	return claim, pv
}

func TestKernelInstallationTransitions(t *testing.T) {
	const id = "0abca429-c61d-4139-9351-ea885cca634f"
	const volume = "fb761a21-0c83-4e60-b2f9-4bd856ca936f"
	const pending = `{"version":1,"phase":"initializing","installation_id":"` + id + `","volume_id":"` + volume + `"}`
	ctx := t.Context()
	claim, pv := installationBinding()
	pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: "example.csi", VolumeHandle: "disk"}
	marker := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "fleet", Name: "kernel-installation", UID: "marker", ResourceVersion: "15"}, Data: map[string]string{"marker.json": pending}}
	proof := kernelSnapshotIdentity{id, volume}
	t.Run("pending-with-volume-name", func(t *testing.T) {
		a := claim.DeepCopy()
		a.Status.Phase = corev1.ClaimPending
		cl := fake.NewClientset(a, pv)
		_, err := initializeKernelMarker(ctx, cl.CoreV1(), "fleet", id, "new-claim")
		if !errors.Is(err, errAwaitKernelBinding) {
			t.Fatalf("mid-bind claim: %v", err)
		}
		for _, action := range cl.Actions() {
			if action.GetVerb() != "get" {
				t.Fatalf("unexpected mutation %s", action.GetVerb())
			}
		}
	})
	t.Run("wait-for-first-consumer", func(t *testing.T) {
		a := claim.DeepCopy()
		a.Status.Phase = corev1.ClaimPending
		a.Spec.VolumeName = ""
		client := fake.NewClientset(a).CoreV1()
		_, err := initializeKernelMarker(ctx, client, "fleet", id, "new-claim")
		if !errors.Is(err, errAwaitKernelBinding) {
			t.Fatalf("pending claim: %v", err)
		}
		if _, err = client.ConfigMaps("fleet").Get(ctx, "kernel-installation", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("unexpected marker: %v", err)
		}
	})
	for _, name := range []string{"no-marker", "no-pvc", "no-pv", "unbound", "replacement", "wrong-volume", "wrong-installation", "no-proof", "restore", "duplicate", "foreign-owner", "lost-version", "deleting", "multiple-keys"} {
		t.Run(name, func(t *testing.T) {
			a, b, m, p := claim.DeepCopy(), pv.DeepCopy(), marker.DeepCopy(), proof
			switch name {
			case "no-marker":
				m.Name = "missing"
			case "no-pvc":
				a.Name = "missing"
			case "no-pv":
				b.Name = "missing"
			case "unbound":
				a.Status.Phase = corev1.ClaimPending
			case "replacement":
				b.UID = id
			case "wrong-volume":
				p.volumeID = id
			case "wrong-installation":
				p.installationID = volume
			case "no-proof":
				p = kernelSnapshotIdentity{}
			case "restore":
				m.Data["marker.json"] = strings.Replace(pending, "initializing", "restoring", 1)
			case "duplicate":
				m.Data["marker.json"] = strings.Replace(pending, "{", `{"phase":"established",`, 1)
			case "foreign-owner":
				m.OwnerReferences = []metav1.OwnerReference{{Name: "foreign"}}
			case "lost-version":
				m.ResourceVersion = ""
			case "deleting":
				now := metav1.Now()
				m.DeletionTimestamp = &now
			case "multiple-keys":
				m.Data["other"] = "unexpected"
			}
			cl := fake.NewClientset(a, b, m)
			if err := establishKernelMarker(ctx, cl.CoreV1(), fixtureReceipt(), func() (kernelReceipt, error) { return fixtureReceipt(), nil }, func() (kernelSnapshotIdentity, error) { return p, nil }); err == nil || errors.Is(err, errAwaitKernelBinding) {
				t.Fatal("unsafe transition")
			}
			for _, action := range cl.Actions() {
				if action.GetVerb() != "get" {
					t.Errorf("unexpected action %s", action.GetVerb())
				}
			}
		})
	}
	t.Run("concurrent-change", func(t *testing.T) {
		cl := fake.NewClientset(claim, pv, marker)
		calls := 0
		cl.PrependReactor("update", "configmaps", func(a ktesting.Action) (bool, runtime.Object, error) {
			calls++
			cm := a.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
			if cm.ResourceVersion != "15" || cm.UID != "marker" {
				t.Fatal("lost compare-and-swap identity")
			}
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, cm.Name, errors.New("changed"))
		})
		if err := establishKernelMarker(ctx, cl.CoreV1(), fixtureReceipt(), func() (kernelReceipt, error) { return fixtureReceipt(), nil }, func() (kernelSnapshotIdentity, error) { return proof, nil }); !apierrors.IsConflict(err) || calls != 1 {
			t.Fatalf("expected one conflict, got %v in %d calls", err, calls)
		}
	})
	t.Run("resume-and-retry-after-success", func(t *testing.T) {
		cl := fake.NewClientset(claim, pv, marker)
		for i := 0; i < 2; i++ {
			if err := establishKernelMarker(ctx, cl.CoreV1(), fixtureReceipt(), func() (kernelReceipt, error) { return fixtureReceipt(), nil }, func() (kernelSnapshotIdentity, error) { return proof, nil }); err != nil {
				t.Fatal(err)
			}
		}
		actions := 0
		for _, action := range cl.Actions() {
			if action.GetVerb() == "update" {
				actions++
			}
		}
		if actions != 1 {
			t.Fatalf("updates %d", actions)
		}
		cm, err := cl.CoreV1().ConfigMaps("fleet").Get(ctx, "kernel-installation", metav1.GetOptions{})
		if err != nil || cm.Data["marker.json"] != strings.Replace(pending, "initializing", "established", 1) {
			t.Fatal("incorrect established marker")
		}
	})
}

// Admission can mutate a ConfigMap before a successful response. A missing or
// unexpected response requires independent owner recovery, never a guessed UID.
func TestInstallerRefusesChangedWriteResponse(t *testing.T) {
	expected := fixtureReceipt()
	for _, verb := range []string{"create", "update"} {
		for _, tc := range []string{"lost-response", "missing-uid", "changed-data", "another-owner", "unexpected-key", "immutable", "deleting"} {
			t.Run(verb+"/"+tc, func(t *testing.T) {
				claim, pv := installationBinding()
				pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: expected.driver, VolumeHandle: expected.handle}
				cl := fake.NewClientset(claim, pv)
				if verb == "update" {
					raw, _ := markerDocument(expected.installation, expected.volumeUID, "initializing")
					cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kernel-installation", Namespace: "fleet", UID: "marker", ResourceVersion: "15"}, Data: map[string]string{"marker.json": raw}}
					if err := cl.Tracker().Add(cm); err != nil {
						t.Fatal(err)
					}
				}
				writes := 0
				cl.PrependReactor(verb, "configmaps", func(a ktesting.Action) (bool, runtime.Object, error) {
					writes++
					cm := a.(interface{ GetObject() runtime.Object }).GetObject().(*corev1.ConfigMap).DeepCopy()
					cm.UID = "marker"
					cm.ResourceVersion = "16"
					switch tc {
					case "lost-response":
						return true, nil, errors.New("unknown write result")
					case "missing-uid":
						cm.UID = ""
					case "changed-data":
						cm.Data["marker.json"] = "{}"
					case "another-owner":
						cm.OwnerReferences = []metav1.OwnerReference{{Name: "other"}}
					case "unexpected-key":
						cm.Data["other"] = "unrelated"
					case "immutable":
						immutable := true
						cm.Immutable = &immutable
					case "deleting":
						now := metav1.Now()
						cm.DeletionTimestamp = &now
					}
					return true, cm, nil
				})
				if verb == "create" {
					uid, err := initializeKernelMarker(t.Context(), cl.CoreV1(), expected.namespace, expected.installation, expected.claimUID)
					if uid != "" || err == nil {
						t.Fatalf("accepted unverifiable creation %q", uid)
					}
				} else {
					err := establishKernelMarker(t.Context(), cl.CoreV1(), expected,
						func() (kernelReceipt, error) { return expected, nil },
						func() (kernelSnapshotIdentity, error) {
							return kernelSnapshotIdentity{expected.installation, expected.volumeUID}, nil
						})
					if err == nil {
						t.Fatal("accepted unverifiable promotion")
					}
				}
				if writes != 1 {
					t.Fatalf("unexpected write count %d", writes)
				}
			})
		}
	}
}
