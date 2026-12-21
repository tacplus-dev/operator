// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func fixtureReceipt() kernelReceipt {
	return kernelReceipt{receiptUID: "receipt-1", cluster: "cluster-test", namespace: "fleet", namespaceUID: "ns-uid", installation: "0abca429-c61d-4139-9351-ea885cca634f", claimUID: "new-claim", markerUID: "marker", volumeUID: "fb761a21-0c83-4e60-b2f9-4bd856ca936f", driver: "example.csi", handle: "disk"}
}

func TestStoppedKernelHandoff(t *testing.T) {
	expected := fixtureReceipt()
	for _, tc := range []string{"no-owner", "lost-owner", "changed-cluster", "changed-namespace", "changed-marker", "changed-volume", "changed-handle", "changed-driver", "missing-receipt", "cut-during-read", "wrong-snapshot", "canceled", "commit-unknown", "receipt-replaced", "receipt-mutable", "pending-replaced", "established-changed", "ok"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			claim, pv := installationBinding()
			pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: expected.driver, VolumeHandle: expected.handle}
			raw, _ := markerDocument(expected.installation, expected.volumeUID, "initializing")
			if tc == "established-changed" {
				raw, _ = markerDocument(expected.installation, expected.volumeUID, "established")
			}
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kernel-installation", Namespace: "fleet", UID: "marker", ResourceVersion: "15"}, Data: map[string]string{"marker.json": raw}}
			if tc == "changed-marker" {
				cm.UID = "other"
			}
			if tc == "changed-volume" {
				pv.UID = "d6db2459-b247-4446-bf1a-86215c9c8958"
			}
			immutable := tc != "receipt-mutable"
			record := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "owner", Name: "binding", UID: "receipt-1"}, Immutable: &immutable, Data: map[string]string{"handle": expected.handle}}
			cl := fake.NewClientset(claim, pv, cm, record)
			seq := ""
			stop := errors.New("interrupted")
			owner := func() (kernelReceipt, error) {
				seq += "F"
				receipt, err := cl.CoreV1().ConfigMaps("owner").Get(ctx, "binding", metav1.GetOptions{})
				if err != nil || receipt.Immutable == nil || !*receipt.Immutable {
					return kernelReceipt{}, stop
				}
				got := expected
				got.receiptUID = string(receipt.UID)
				got.handle = receipt.Data["handle"]
				switch tc {
				case "no-owner":
					return kernelReceipt{}, stop
				case "lost-owner":
					if len(seq) > 1 {
						return kernelReceipt{}, stop
					}
				case "changed-cluster":
					got.cluster = "other"
				case "changed-namespace":
					got.namespaceUID = "other"
				case "missing-receipt":
					return kernelReceipt{}, nil
				}
				return got, nil
			}
			read := func() (kernelSnapshotIdentity, error) {
				seq += "R"
				got := kernelSnapshotIdentity{expected.installation, expected.volumeUID}
				switch tc {
				case "pending-replaced", "established-changed":
					changed := cm.DeepCopy()
					changed.ResourceVersion = "16"
					if tc == "pending-replaced" {
						changed.UID = "replacement"
					}
					if err := cl.Tracker().Update(corev1.SchemeGroupVersion.WithResource("configmaps"), changed, "fleet"); err != nil {
						t.Fatal(err)
					}
				case "receipt-replaced":
					copy := record.DeepCopy()
					copy.UID = "receipt-2"
					if err := cl.Tracker().Update(corev1.SchemeGroupVersion.WithResource("configmaps"), copy, "owner"); err != nil {
						t.Fatal(err)
					}
				case "cut-during-read":
					return kernelSnapshotIdentity{}, stop
				case "wrong-snapshot":
					got.installationID = expected.volumeUID
				case "canceled":
					cancel()
				case "changed-handle", "changed-driver":
					cl.PrependReactor("get", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
						v := pv.DeepCopy()
						if tc == "changed-handle" {
							v.Spec.CSI.VolumeHandle = "other"
						} else {
							v.Spec.CSI.Driver = "other"
						}
						return true, v, nil
					})
				}
				return got, nil
			}
			cl.PrependReactor("update", "configmaps", func(a ktesting.Action) (bool, runtime.Object, error) {
				if tc == "pending-replaced" {
					// The fake tracker does not enforce API server preconditions.
					stored, err := cl.Tracker().Get(a.GetResource(), "fleet", "kernel-installation")
					if err != nil {
						t.Fatal(err)
					}
					live := stored.(*corev1.ConfigMap)
					attempted := a.(ktesting.UpdateAction).GetObject().(*corev1.ConfigMap)
					if attempted.UID != "marker" || attempted.ResourceVersion != "15" || live.UID == attempted.UID || live.ResourceVersion == attempted.ResourceVersion {
						t.Fatal("lost original update preconditions")
					}
					seq += "C"
					return true, nil, stop
				}
				seq += "W"
				if tc == "commit-unknown" {
					update := a.(ktesting.UpdateAction).GetObject()
					if err := cl.Tracker().Update(a.GetResource(), update, "fleet"); err != nil {
						t.Fatal(err)
					}
					return true, nil, stop
				}
				return false, nil, nil
			})
			run := func() error { return establishKernelMarker(ctx, cl.CoreV1(), expected, owner, nil, read) }
			err := run()
			if tc == "ok" || tc == "commit-unknown" {
				if (err != nil) != (tc == "commit-unknown") || seq != "FRFW" {
					t.Fatalf("first attempt %v %q", err, seq)
				}
				if err := run(); err != nil || seq != "FRFWFRF" {
					t.Fatalf("retry %v %q", err, seq)
				}
				return
			}
			if err == nil || strings.Contains(seq, "W") {
				t.Fatalf("unsafe handoff %v %q", err, seq)
			}
			if (tc == "pending-replaced" && seq != "FRFC") || (tc == "established-changed" && seq != "FRF") {
				t.Fatalf("missing marker recheck %q", seq)
			}
			switch tc {
			case "changed-marker", "changed-volume", "no-owner", "changed-cluster", "changed-namespace", "missing-receipt":
				if seq != "F" {
					t.Fatalf("mounted before owner and binding checks %q", seq)
				}
			}
		})
	}
}
