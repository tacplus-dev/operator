// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"testing"

	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestInstallerKernelLifecycle(t *testing.T) {
	// B bind and detach, S stage, C create marker, R record receipt,
	// I initialize and detach, V verify stopped disk, P promote marker.
	for _, tc := range []struct {
		name, steps string
	}{
		{"immediate", "SCRIVP"},
		{"delayed", "BSCRIVP"},
		{"stale-marker", ""},
		{"immediate-pending", ""},
		{"mid-binding", ""},
		{"unapproved-class", ""},
		{"claim-lost-before-bind", ""},
		{"owner-lost-before-bind", ""},
		{"at-detach", "B"},
		{"still-pending", "B"},
		{"changed-claim", "B"},
		{"lost-owner", "B"},
		{"lost-seal", "S"},
		{"missing-bound-claim", ""},
		{"wrong-driver", ""},
		{"wrong-stage", "S"},
		{"changed-volume", "S"},
		{"lost-create", "SC"},
		{"lost-receipt", "SCR"},
		{"changed-receipt", "SCR"},
		{"interrupted-init", "SCRI"},
		{"marker-changed-during-init", "SCRI"},
		{"owner-lost-during-init", "SCRI"},
		{"verification-failed", "SCRIV"},
		{"wrong-disk", "SCRIV"},
		{"missing-proof", "SCRIV"},
		{"lost-promotion", "SCRIVP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			stop := errors.New("interrupted")
			want := fixtureReceipt()
			fresh := want
			fresh.receiptUID, fresh.markerUID, fresh.volumeUID, fresh.handle = "", "", "", ""
			current := fresh
			claim, pv := installationBinding()
			pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: want.driver, VolumeHandle: want.handle}
			if tc.name == "wrong-driver" {
				pv.Spec.CSI.Driver = "other"
			}
			start := claim.DeepCopy()
			mode := storagev1.VolumeBindingWaitForFirstConsumer
			class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "zonal"}, Provisioner: want.driver, VolumeBindingMode: &mode}
			start.Spec.StorageClassName = &class.Name
			switch tc.name {
			case "immediate-pending":
				mode = storagev1.VolumeBindingImmediate
			case "unapproved-class":
				class.Provisioner = "other"
			}
			switch tc.name {
			case "delayed", "stale-marker", "immediate-pending", "unapproved-class", "claim-lost-before-bind", "owner-lost-before-bind", "at-detach", "still-pending", "changed-claim", "lost-owner":
				start.Status.Phase = corev1.ClaimPending
				start.Spec.VolumeName = ""
			case "mid-binding":
				start.Status.Phase = corev1.ClaimPending
			}
			cl := fake.NewClientset(start, pv, class)
			if tc.name == "owner-lost-before-bind" {
				cl.PrependReactor("get", "storageclasses", func(ktesting.Action) (bool, runtime.Object, error) {
					current.namespaceUID = "replacement"
					return false, nil, nil
				})
			}
			if tc.name == "claim-lost-before-bind" {
				gets := 0
				cl.PrependReactor("get", "persistentvolumeclaims", func(a ktesting.Action) (bool, runtime.Object, error) {
					gets++
					if gets == 2 {
						changed := start.DeepCopy()
						changed.Status.Phase = corev1.ClaimLost
						return true, changed, nil
					}
					return false, nil, nil
				})
			}
			if tc.name == "missing-bound-claim" {
				if err := cl.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("persistentvolumeclaims"), "fleet", claim.Name); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "stale-marker" {
				if err := cl.Tracker().Add(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "fleet", Name: "kernel-installation"}}); err != nil {
					t.Fatal(err)
				}
			}
			var staged, disk *protoKernel.KernelInstallation
			steps := ""
			cl.PrependReactor("create", "configmaps", func(a ktesting.Action) (bool, runtime.Object, error) {
				steps += "C"
				m := a.(ktesting.CreateAction).GetObject().(*corev1.ConfigMap)
				m.UID, m.ResourceVersion = "marker", "1"
				if tc.name == "lost-create" {
					if err := cl.Tracker().Add(m); err != nil {
						t.Fatal(err)
					}
					return true, nil, stop
				}
				return false, nil, nil
			})
			cl.PrependReactor("update", "configmaps", func(a ktesting.Action) (bool, runtime.Object, error) {
				steps += "P"
				if tc.name == "lost-promotion" {
					if err := cl.Tracker().Update(a.GetResource(), a.(ktesting.UpdateAction).GetObject(), "fleet"); err != nil {
						t.Fatal(err)
					}
					return true, nil, stop
				}
				return false, nil, nil
			})
			i := kernelInstaller{
				client: cl,
				owner:  func() (kernelReceipt, error) { return current, nil },
				bind: func(context.Context, kernelReceipt) error {
					steps += "B"
					switch tc.name {
					case "at-detach":
						return stop
					case "still-pending":
						return nil
					case "changed-claim":
						claim.UID = "another-claim"
					case "lost-owner":
						current.namespaceUID = "replacement"
					}
					return cl.Tracker().Update(corev1.SchemeGroupVersion.WithResource("persistentvolumeclaims"), claim, "fleet")
				},
				stage: func(_ context.Context, r kernelReceipt) (*protoKernel.Config, error) {
					steps += "S"
					if r.volumeUID != want.volumeUID || r.handle != want.handle {
						t.Fatal("staged before verified binding")
					}
					if tc.name == "changed-volume" {
						pv.Spec.CSI.VolumeHandle = "replacement"
						if err := cl.Tracker().Update(corev1.SchemeGroupVersion.WithResource("persistentvolumes"), pv, ""); err != nil {
							t.Fatal(err)
						}
					}
					if tc.name == "lost-seal" {
						current.claimUID = "other"
					}
					if tc.name == "wrong-stage" {
						r.volumeUID = want.installation
					}
					staged = &protoKernel.KernelInstallation{InstallationId: r.installation, VolumeId: r.volumeUID}
					return &protoKernel.Config{Installation: staged}, nil
				},
				record: func(_ context.Context, r kernelReceipt) (string, error) {
					steps += "R"
					if tc.name == "lost-receipt" {
						return "", stop
					}
					r.receiptUID = want.receiptUID
					if r != want {
						t.Fatal("wrong owner receipt")
					}
					current = r
					if tc.name == "changed-receipt" {
						current.receiptUID = "other"
					}
					return r.receiptUID, nil
				},
				initialize: func(_ context.Context, r kernelReceipt) error {
					steps += "I"
					if r != want {
						t.Fatal("initialized against wrong binding")
					}
					if tc.name == "marker-changed-during-init" {
						m, err := cl.CoreV1().ConfigMaps("fleet").Get(ctx, "kernel-installation", metav1.GetOptions{})
						if err != nil {
							t.Fatal(err)
						}
						m.ResourceVersion = "2"
						if err := cl.Tracker().Update(corev1.SchemeGroupVersion.WithResource("configmaps"), m, "fleet"); err != nil {
							t.Fatal(err)
						}
						return nil
					}
					if tc.name == "owner-lost-during-init" {
						current.namespaceUID = "other"
					}
					if tc.name == "interrupted-init" && steps == "SCRI" {
						return stop
					}
					disk = &protoKernel.KernelInstallation{InstallationId: staged.InstallationId, VolumeId: staged.VolumeId}
					return nil
				},
				verify: func(context.Context, kernelReceipt) (*protoKernel.KernelInstallation, error) {
					steps += "V"
					if tc.name == "verification-failed" {
						return nil, stop
					}
					if tc.name == "missing-proof" {
						return nil, nil
					}
					if tc.name == "wrong-disk" {
						disk.InstallationId = want.volumeUID
					}
					return disk, nil
				},
			}
			err := i.start(ctx, fresh)
			ok := tc.name == "immediate" || tc.name == "delayed"
			if steps != tc.steps || (err == nil) != ok {
				t.Fatalf("steps %q, error %v", steps, err)
			}
			switch tc.name {
			case "immediate", "delayed", "lost-promotion":
				if err := i.resume(ctx, want); err != nil || steps != tc.steps+"V" {
					t.Fatalf("established restart %q: %v", steps, err)
				}
			case "interrupted-init":
				if err := i.resume(ctx, want); err != nil || steps != tc.steps+"IVP" {
					t.Fatalf("pending retry %q: %v", steps, err)
				}
			case "lost-create", "lost-receipt":
				if err := i.start(ctx, fresh); err == nil || steps != tc.steps {
					t.Fatal("adopted an unowned marker")
				}
			}
		})
	}
}
