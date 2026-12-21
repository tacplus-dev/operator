// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// The staged document includes both existing bootstrap tenants. The installer
// uses the ordinary mixed deployment render, including the existing image pins.
func stagedInstallerFixture(t *testing.T, r kernelReceipt, scenario string) []byte {
	t.Helper()
	dir := uniConfigFixture(t)
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	template := typedFixtureConfig()
	cfg.Namespace, cfg.Deployment = "", template.Deployment
	cfg.Tenants, cfg.TenantIds = template.Tenants, template.TenantIds
	cfg.TenantTypes, cfg.TenantTyping = template.TenantTypes, template.TenantTyping
	cfg.Topology.KernelNodes = 1
	switch scenario {
	case "wrong-installation":
		r.installation = r.volumeUID
	case "wrong-namespace":
		cfg.Deployment = "different"
	case "generate-only":
		cfg.Mode = protoOperator.OperatorMode_GENERATE_ONLY
	case "missing-cluster":
		r.cluster = ""
	case "wrong-cluster":
		r.cluster = "another-private-cluster"
	}
	if err := SaveSettings(dir, cfg); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "services", "kernel.yaml"),
		"cluster_id: "+r.cluster+"\ninstallation:\n  installation_id: "+r.installation+"\n  volume_id: "+r.volumeUID+"\n")
	uc, err := AssembleUniConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	return mustUniConfigYAML(t, uc)
}

func TestInstallerKernelLifecycle(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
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
		{"empty-stage", "S"},
		{"stage-error", "S"},
		{"wrong-installation", "S"},
		{"wrong-namespace", "S"},
		{"generate-only", "S"},
		{"wrong-cluster", "S"},
		{"missing-cluster", "S"},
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
		{"invalid-json", "SCRIV"},
		{"unknown-field", "SCRIV"},
		{"duplicate-field", "SCRIV"},
		{"partial-output", "SCRIV"},
		{"extra-output", "SCRIV"},
		{"failed-with-proof", "SCRIV"},
		{"lost-promotion", "SCRIVP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			stop := errors.New("interrupted")
			want := fixtureReceipt()
			want.namespace = "tac-prod"
			fresh := want
			fresh.receiptUID, fresh.markerUID, fresh.volumeUID, fresh.handle = "", "", "", ""
			current := fresh
			claim, pv := installationBinding()
			claim.Namespace, pv.Spec.ClaimRef.Namespace = want.namespace, want.namespace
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
				if err := cl.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("persistentvolumeclaims"), want.namespace, claim.Name); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "stale-marker" {
				if err := cl.Tracker().Add(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: want.namespace, Name: "kernel-installation"}}); err != nil {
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
					if err := cl.Tracker().Update(a.GetResource(), a.(ktesting.UpdateAction).GetObject(), want.namespace); err != nil {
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
					return cl.Tracker().Update(corev1.SchemeGroupVersion.WithResource("persistentvolumeclaims"), claim, want.namespace)
				},
				stage: func(_ context.Context, r kernelReceipt) ([]byte, error) {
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
					if tc.name == "stage-error" {
						return nil, errors.New("private-cluster")
					}
					if tc.name == "empty-stage" {
						return nil, nil
					}
					return stagedInstallerFixture(t, r, tc.name), nil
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
						m, err := cl.CoreV1().ConfigMaps(want.namespace).Get(ctx, "kernel-installation", metav1.GetOptions{})
						if err != nil {
							t.Fatal(err)
						}
						m.ResourceVersion = "2"
						if err := cl.Tracker().Update(corev1.SchemeGroupVersion.WithResource("configmaps"), m, want.namespace); err != nil {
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
				verify: func(context.Context, kernelReceipt) ([]byte, error) {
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
					// VerifyInstallation prints one generated KernelInstallation and a newline.
					output, err := protoKernel.KernelInstallationToJSON(disk)
					if err != nil {
						t.Fatal(err)
					}
					switch tc.name {
					case "invalid-json":
						return []byte("unexpected-private-diagnostic"), nil
					case "unknown-field":
						return append([]byte(`{"private-cluster":true,`), output[1:]...), nil
					case "duplicate-field":
						return append([]byte(`{"installation_id":"`+disk.InstallationId+`",`), output[1:]...), nil
					case "partial-output":
						return []byte(`{"installation_id":"` + disk.InstallationId + `"}`), nil
					case "extra-output":
						return append(output, output...), nil
					case "failed-with-proof":
						return output, errors.New("unexpected-private-diagnostic")
					}
					return append(output, '\n'), nil
				},
			}
			err := i.start(ctx, fresh)
			if err != nil && (strings.Contains(err.Error(), "private-cluster") || strings.Contains(err.Error(), "unexpected-private-diagnostic") || strings.Contains(err.Error(), want.installation)) {
				t.Fatal("staged config value exposed in installer error")
			}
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
