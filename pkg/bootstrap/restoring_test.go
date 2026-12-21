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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// Shared with Kernel's restore-only reader. No trailing newline.
const restoreVector = `{"version":1,"phase":"restoring","installation_id":"d3db2459-b247-4446-bf1a-86215c9c8958","volume_id":"ab9b2459-b247-4446-bf1a-86215c9c8958","manifest_sha256":"abababababababababababababababababababababababababababababababab","targets_sha256":"cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"}`

func TestOfflineRestoreMarker(t *testing.T) {
	r := fixtureReceipt()
	r.installation = "d3db2459-b247-4446-bf1a-86215c9c8958"
	r.volumeUID = "ab9b2459-b247-4446-bf1a-86215c9c8958"
	pin := restoreBinding{receipt: r}
	for i := range pin.manifest {
		pin.manifest[i] = 0xab
		pin.targets[i] = 0xcd
	}
	for _, tc := range []string{"exact", "missing-owner", "missing-observation", "lost-fence", "lost-during-get", "changed-pin", "read-failed", "canceled", "incomplete", "zero-manifest", "zero-targets", "other-installation", "other-volume", "wrong-driver", "wrong-handle", "wrong-claim", "other-manifest", "other-targets", "recreated", "extra-data", "uppercase", "duplicate", "pending", "established", "newline", "replay"} {
		t.Run(tc, func(t *testing.T) {
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kernel-installation", Namespace: "fleet", UID: "marker", ResourceVersion: "1"}, Data: map[string]string{"marker.json": restoreVector}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			want := pin
			got := pin.expected()
			owner := func() (restoreBinding, error) { return want, nil }
			observed := func() (restoreObservation, error) { return got, nil }
			switch tc {
			case "missing-owner":
				owner = nil
			case "missing-observation":
				observed = nil
			case "lost-fence":
				owner = func() (restoreBinding, error) { return want, errors.New("lost ownership") }
			case "changed-pin":
				observed = func() (restoreObservation, error) { want.targets[0]++; return got, nil }
			case "read-failed":
				observed = func() (restoreObservation, error) { return got, errors.New("incomplete inventory") }
			case "canceled":
				observed = func() (restoreObservation, error) { cancel(); return got, nil }
			case "incomplete":
				want.receipt.receiptUID = ""
				got = want.expected()
			case "zero-manifest":
				want.manifest = [32]byte{}
				got = want.expected()
				cm.Data["marker.json"] = strings.ReplaceAll(restoreVector, strings.Repeat("ab", 32), strings.Repeat("00", 32))
			case "zero-targets":
				want.targets = [32]byte{}
				got = want.expected()
				cm.Data["marker.json"] = strings.ReplaceAll(restoreVector, strings.Repeat("cd", 32), strings.Repeat("00", 32))
			case "other-installation":
				got.installation = fixtureReceipt().installation
			case "other-volume":
				got.volumeUID = fixtureReceipt().volumeUID
			case "wrong-driver":
				got.driver = "other"
			case "wrong-handle":
				got.handle = "other"
			case "wrong-claim":
				got.claimUID = "other"
			case "other-manifest":
				got.manifest[0]++
			case "other-targets":
				got.targets[0]++
			case "recreated":
				cm.UID = "other"
			case "extra-data":
				cm.Data["sidecar"] = "untrusted"
			case "uppercase":
				cm.Data["marker.json"] = strings.ReplaceAll(restoreVector, strings.Repeat("ab", 32), strings.Repeat("AB", 32))
			case "duplicate":
				cm.Data["marker.json"] = strings.Replace(restoreVector, "{", `{"version":1,`, 1)
			case "pending", "established":
				phase := "initializing"
				if tc == "established" {
					phase = tc
				}
				cm.Data["marker.json"], _ = markerDocument(r.installation, r.volumeUID, phase)
			case "newline":
				cm.Data["marker.json"] += "\n"
			case "replay":
				want.targets[0]++
				got = want.expected()
			}
			cl := fake.NewClientset(cm)
			if tc == "lost-during-get" {
				var lost error
				owner = func() (restoreBinding, error) { return want, lost }
				cl.PrependReactor("get", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
					lost = errors.New("lost ownership while reading marker")
					return false, nil, nil
				})
			}
			err := verifyRestoringMarker(ctx, cl.CoreV1(), owner, observed)
			if (err == nil) != (tc == "exact") {
				t.Fatalf("unexpected verification result: %v", err)
			}
			switch tc {
			case "zero-manifest", "zero-targets", "incomplete":
				if err.Error() != "incomplete offline restore binding" {
					t.Fatal(err)
				}
			case "changed-pin":
				if err.Error() != "offline restore authorization changed" {
					t.Fatal(err)
				}
			}
			for _, action := range cl.Actions() {
				if action.GetVerb() != "get" {
					t.Fatalf("restore modified state: %s", action.GetVerb())
				}
			}
			if tc != "exact" {
				return
			}
			claim, pv := installationBinding()
			pv.UID = types.UID(r.volumeUID)
			pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: r.driver, VolumeHandle: r.handle}
			cl = fake.NewClientset(claim, pv, cm)
			err = establishKernelMarker(t.Context(), cl.CoreV1(), r, func() (kernelReceipt, error) { return r, nil }, func() error { t.Fatal("initialized restoring volume"); return nil }, func() (kernelSnapshotIdentity, error) {
				t.Fatal("accepted restoring marker as startup")
				return kernelSnapshotIdentity{}, nil
			})
			if err == nil {
				t.Fatal("promoted a restoring marker")
			}
		})
	}
}
