// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func TestOfflineRestorePod(t *testing.T) {
	for _, tc := range []string{"success", "exit", "cancel", "cancel-running", "version", "limit", "alias", "marker", "unbounded", "missing", "fence", "owner", "approval", "latest", "observation", "exclusion", "pipeline"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			r := fixtureReceipt()
			b := restoreBinding{receipt: r, manifest: [32]byte{0xab}, targets: [32]byte{0xcd}}
			raw, err := b.document()
			if err != nil {
				t.Fatal(err)
			}
			m := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kernel-installation", Namespace: r.namespace, UID: types.UID(r.markerUID), ResourceVersion: "17"}, Data: map[string]string{"marker.json": raw}}
			input := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "input", Namespace: r.namespace, UID: "input-id"}, Immutable: ptr.To(true), Data: map[string][]byte{"marker.json": []byte(raw), "bootstrap.yaml": []byte("config")}}
			ns := func(name, uid string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}}
			}
			claim, pv := installationBinding()
			pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: r.driver, VolumeHandle: r.handle}
			pv.Spec.StorageClassName = "zonal"
			pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
			pv.Annotations = map[string]string{"pv.kubernetes.io/provisioned-by": r.driver}
			class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "zonal", UID: "sc"}, Provisioner: r.driver, VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer), ReclaimPolicy: ptr.To(corev1.PersistentVolumeReclaimDelete)}
			driver := &storagev1.CSIDriver{ObjectMeta: metav1.ObjectMeta{Name: r.driver, UID: "driver"}, Spec: storagev1.CSIDriverSpec{AttachRequired: ptr.To(true)}}
			in := restorePodInputs{image: "kernel@sha256:" + strings.Repeat("a", 64), secret: "input", secretUID: "input-id", markerVersion: "17", stopped: "old", copy: "backup", pinned: "latest", measured: "observed", maxBytes: 12345}
			switch tc {
			case "cancel":
				cancel()
			case "version":
				in.markerVersion = "16"
			case "limit":
				in.maxBytes = 0
			case "alias":
				in.copy = "data-kernel-0"
			case "marker":
				input.Data["marker.json"] = []byte("other")
			}
			cl := fake.NewClientset(m, input, claim, pv, class, driver, ns("kube-system", "cluster"), ns("owner", "owner-id"), ns(r.namespace, r.namespaceUID), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}})
			plan := KernelRestore{
				Target: FreshFleetTarget{ProjectID: "1", PipelineID: "2", ClusterID: r.cluster, InstallationID: r.installation,
					Namespace: r.namespace, NamespaceUID: r.namespaceUID, ClusterUID: "cluster", OwnerNamespace: "owner",
					OwnerNamespaceUID: "owner-id", StorageClass: "zonal", StorageClassUID: "sc", Driver: r.driver, DriverUID: "driver"},
				ReceiptUID: r.receiptUID, ClaimUID: r.claimUID, MarkerUID: r.markerUID, VolumeUID: r.volumeUID, Handle: r.handle,
				Manifest: b.manifest, Targets: b.targets, Image: in.image, Secret: in.secret, SecretUID: in.secretUID,
				MarkerVersion: in.markerVersion, Stopped: in.stopped, Copy: in.copy, Pinned: in.pinned, Measured: in.measured, MaxBytes: in.maxBytes,
			}
			calls, deletes, owners := 0, 0, 0
			fencedDuringPod := false
			cl.PrependReactor("delete", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
				deletes++
				return false, nil, nil
			})
			cl.PrependReactor("create", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
				calls++
				p := action.(ktesting.CreateAction).GetObject().(*corev1.Pod)
				c := p.Spec.Containers[0]
				want := []string{"java", "-cp", "/app/kernel.jar", "com.github.tacplusdev.kernel.cluster.RestoreInstallation",
					"--config", "/etc/tacplus/bootstrap.yaml", "--stopped", "/restore/stopped/kernel", "--copy", "/restore/copy",
					"--replacement", "/app/data/kernel", "--pinned", "/restore/pinned", "--measured", "/restore/measured",
					"--manifest-sha256", "ab" + strings.Repeat("0", 62),
					"--targets-sha256", "cd" + strings.Repeat("0", 62), "--max-bytes", "12345"}
				if !slices.Equal(c.Command, want) || len(c.Args) != 0 || c.Image != in.image || p.Spec.RestartPolicy != corev1.RestartPolicyNever {
					t.Fatalf("unexpected restore command %q", c.Command)
				}
				if len(c.VolumeMounts) != 6 || c.VolumeMounts[0].MountPath != "/app/data" || c.VolumeMounts[0].ReadOnly || p.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly || p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "data-kernel-0" || !c.VolumeMounts[1].ReadOnly || p.Spec.Volumes[1].Secret.SecretName != in.secret {
					t.Fatal("incorrect replacement or input mount")
				}
				for i, name := range []string{"old", "backup", "latest", "observed"} {
					v, mount := p.Spec.Volumes[i+2], c.VolumeMounts[i+2]
					if v.PersistentVolumeClaim.ClaimName != name || !v.PersistentVolumeClaim.ReadOnly || !mount.ReadOnly || mount.Name != v.Name || mount.MountPath != []string{"/restore/stopped", want[9], want[13], want[15]}[i] {
						t.Fatalf("incorrect mount for %s", name)
					}
				}
				p.Name, p.UID = "restore", "pod-id"
				p.Status.Phase = corev1.PodSucceeded
				exit := &corev1.ContainerStateTerminated{}
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "offline", State: corev1.ContainerState{Terminated: exit}}}
				if tc == "exit" {
					exit.ExitCode = 1
				}
				if tc == "cancel-running" {
					p.Status.Phase = corev1.PodRunning
					cancel()
				}
				return false, nil, nil
			})
			auth := KernelRestoreAuthority{
				Fence: func(ctx context.Context) error {
					if calls > deletes {
						fencedDuringPod = true
					}
					if tc == "fence" {
						return errors.New("lost fence")
					}
					return ctx.Err()
				},
				Owner: func(context.Context) (KernelRestore, error) {
					owners++
					if calls != 0 {
						t.Fatal("Owner called after pod creation began")
					}
					current := plan
					if tc == "owner" {
						current.SecretUID = "other"
					}
					return current, nil
				},
				Approval: func(context.Context) (KernelRestore, [32]byte, error) {
					approved, latest := plan, b.manifest
					if tc == "approval" {
						approved.Copy = "other"
					}
					if tc == "latest" {
						latest[0]++
					}
					return approved, latest, nil
				},
				Observe: func(context.Context) (KernelRestoreObservation, error) {
					got := KernelRestoreObservation{r.installation, r.volumeUID, r.claimUID, r.driver, r.handle, b.manifest, b.targets}
					if tc == "observation" {
						got.Targets[0]++
					}
					return got, nil
				},
				Exclusion: func(context.Context, KernelRestore) (KernelRestoreExclusion, error) {
					return KernelRestoreExclusion{true, true, true, true, true, true, true, tc != "exclusion"}, nil
				},
			}
			switch tc {
			case "unbounded":
				ctx = context.Background()
			case "missing":
				auth.Observe = nil
			case "pipeline":
				plan.Target.PipelineID = ""
			}
			err = RestoreKernelOffline(ctx, cl, plan, auth)
			if tc == "success" && (owners != 3 || !fencedDuringPod) {
				t.Fatalf("owners=%d fenced during pod=%v", owners, fencedDuringPod)
			}
			wantCalls := 0
			if tc == "success" || tc == "exit" || tc == "cancel-running" {
				wantCalls = 1
			}
			if calls != wantCalls || deletes != wantCalls || (err == nil) != (tc == "success") || (strings.HasPrefix(tc, "cancel") && !errors.Is(err, context.Canceled)) || (tc == "exit" && err.Error() != "offline kernel operation failed") {
				t.Fatalf("calls=%d deletes=%d err=%v", calls, deletes, err)
			}
		})
	}
}
