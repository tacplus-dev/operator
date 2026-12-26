// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
			wantErr := "unexpected offline restoring marker"
			switch tc {
			case "exact":
				wantErr = ""
			case "missing-owner", "missing-observation":
				wantErr = "missing offline restore evidence"
			case "lost-fence":
				wantErr = "lost ownership"
			case "lost-during-get":
				wantErr = "lost ownership while reading marker"
			case "read-failed":
				wantErr = "incomplete inventory"
			case "canceled":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation, got %v", err)
				}
				wantErr = context.Canceled.Error()
			case "zero-manifest", "zero-targets", "incomplete":
				wantErr = "incomplete offline restore binding"
			case "changed-pin":
				wantErr = "offline restore authorization changed"
			case "other-installation", "other-volume", "wrong-driver", "wrong-handle", "wrong-claim", "other-manifest", "other-targets":
				wantErr = "offline restore evidence mismatch"
			}
			if (err == nil) != (wantErr == "") || (err != nil && err.Error() != wantErr) {
				t.Fatalf("got %v, want %q", err, wantErr)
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
			if err == nil || err.Error() != "unexpected installation document" {
				t.Fatalf("expected startup refusal for restoring marker, got %v", err)
			}
		})
	}
}

func TestOfflineRestoreHandoff(t *testing.T) {
	const (
		changed  = "offline restore authorization changed"
		stale    = "offline restore approval or publication is not current"
		unsafe   = "offline restore exclusion not confirmed"
		marker   = "offline restoring marker changed"
		mismatch = "offline restore evidence mismatch"
	)
	lost := errors.New("lost installation ownership")
	unavailable := errors.New("evidence unavailable")
	unknown := errors.New("unknown dispatch result")
	for _, tc := range []struct {
		name, reason string
		cause        error
	}{
		{"nil-owner", "missing offline restore evidence", nil},
		{"nil-observation", "missing offline restore evidence", nil},
		{"nil-dispatch", "missing offline restore dispatch", nil},
		{"nil-approval", "missing offline restore guards", nil},
		{"nil-exclusion", "missing offline restore guards", nil},
		{"lost-after-verification", "", lost},
		{"lost-during-reread", "", lost},
		{"wrong-observation", mismatch, nil},
		{"observation-drift", mismatch, nil},
		{"observation-error", "", unavailable},
		{"receipt", changed, nil},
		{"manifest", changed, nil},
		{"targets", changed, nil},
		{"missing-version", "unexpected offline restoring marker", nil},
		{"marker-uid", marker, nil},
		{"marker-version", marker, nil},
		{"marker-data", marker, nil},
		{"marker-missing", "", apierrors.NewNotFound(corev1.Resource("configmaps"), "kernel-installation")},
		{"marker-error", "", unavailable},
		{"volume", "kernel storage does not match owner receipt", nil},
		{"missing-volume", "", apierrors.NewNotFound(corev1.Resource("persistentvolumes"), "disk")},
		{"unbound-volume", "kernel volume does not match the fresh claim", nil},
		{"pending-claim", "", errAwaitKernelBinding},
		{"claim-uid", "expected a fresh exclusive kernel claim", nil},
		{"missing-approval", stale, nil},
		{"expired-approval", "", unavailable},
		{"approval-drift", stale, nil},
		{"missing-publication", stale, nil},
		{"new-publication", stale, nil},
		{"exclusion-error", "", unavailable},
		{"missing-exclusion", unsafe, nil},
		{"lost-exclusion", unsafe, nil},
		{"running-source", unsafe, nil},
		{"attached-source", unsafe, nil},
		{"writable-source", unsafe, nil},
		{"writable-copy", unsafe, nil},
		{"consumer-pod", unsafe, nil},
		{"used-replacement", unsafe, nil},
		{"attached-replacement", unsafe, nil},
		{"cancel-reread", "", context.Canceled},
		{"cancel", "", context.Canceled},
		{"dispatch-error", "", unknown},
		{"exact", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := fixtureReceipt()
			pin := restoreBinding{receipt: r, manifest: [32]byte{1}, targets: [32]byte{2}}
			raw, err := pin.document()
			if err != nil {
				t.Fatal(err)
			}
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kernel-installation", Namespace: r.namespace, UID: types.UID(r.markerUID), ResourceVersion: "rv-17"}, Data: map[string]string{"marker.json": raw}}
			claim, pv := installationBinding()
			pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: r.driver, VolumeHandle: r.handle}
			switch tc.name {
			case "missing-version":
				cm.ResourceVersion = ""
			case "volume":
				pv.Spec.CSI.VolumeHandle = "other"
			case "unbound-volume":
				pv.Status.Phase = corev1.VolumeAvailable
			case "pending-claim":
				claim.Status.Phase = corev1.ClaimPending
			case "claim-uid":
				claim.UID = "other"
			}
			cl := fake.NewClientset(claim, pv, cm)
			if tc.name == "missing-volume" {
				cl = fake.NewClientset(claim, cm)
			}
			reads, checks, observations := 0, 0, 0
			var ownerErr error
			cl.PrependReactor("get", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
				if tc.name == "lost-during-reread" {
					if reads != 1 || checks != 2 {
						t.Fatal("unexpected ownership loss point")
					}
					ownerErr = lost
				}
				return false, nil, nil
			})
			cl.PrependReactor("get", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
				reads++
				current := cm.DeepCopy()
				if reads == 2 {
					switch tc.name {
					case "cancel-reread":
						cancel()
					case "marker-uid":
						current.UID = "other"
					case "marker-version":
						current.ResourceVersion = "2"
					case "marker-data":
						current.Data["marker.json"] += "\n"
					case "marker-missing", "marker-error":
						return true, nil, tc.cause
					}
				}
				return true, current, nil
			})
			owner := func() (restoreBinding, error) {
				checks++
				current := pin
				if checks > 2 {
					switch tc.name {
					case "lost-after-verification":
						return current, lost
					case "receipt":
						current.receipt.receiptUID = "other"
					case "manifest":
						current.manifest[0]++
					case "targets":
						current.targets[0]++
					case "cancel":
						cancel()
					}
				}
				return current, ownerErr
			}
			observe := func() (restoreObservation, error) {
				observations++
				got := pin.expected()
				if tc.name == "wrong-observation" || (tc.name == "observation-drift" && reads == 2) {
					got.targets[0]++
				}
				if tc.name == "observation-error" && reads == 2 {
					return got, unavailable
				}
				return got, nil
			}
			approvals, exclusions := 0, 0
			var guards restoreGuards
			guards.approval = func() (restoreBinding, [32]byte, error) {
				approvals++
				current, latest := pin, pin.manifest
				if tc.name == "missing-approval" {
					current = restoreBinding{}
				}
				if tc.name == "missing-publication" {
					latest = [32]byte{}
				}
				if observations == 2 {
					switch tc.name {
					case "expired-approval":
						return current, latest, unavailable
					case "approval-drift":
						current.receipt.receiptUID = "other"
					case "new-publication":
						latest[0]++
					}
				}
				return current, latest, nil
			}
			guards.exclusion = func(binding restoreBinding) (restoreExclusion, error) {
				exclusions++
				if binding != pin {
					t.Fatal("checked exclusion for another binding")
				}
				state := restoreExclusion{trafficAndWritersExcluded: true, sourceStopped: true, sourceDetached: true,
					sourceReadOnly: true, copyReadOnly: true, noConsumerPods: true, replacementFresh: true, replacementDetached: true}
				if tc.name == "missing-exclusion" {
					return restoreExclusion{}, nil
				}
				if observations == 2 {
					switch tc.name {
					case "exclusion-error":
						return state, unavailable
					case "lost-exclusion":
						state.trafficAndWritersExcluded = false
					case "running-source":
						state.sourceStopped = false
					case "attached-source":
						state.sourceDetached = false
					case "writable-source":
						state.sourceReadOnly = false
					case "writable-copy":
						state.copyReadOnly = false
					case "consumer-pod":
						state.noConsumerPods = false
					case "used-replacement":
						state.replacementFresh = false
					case "attached-replacement":
						state.replacementDetached = false
					}
				}
				return state, nil
			}
			calls := 0
			dispatch := func(got restoreBinding, version string) error {
				calls++
				if got != pin || version != cm.ResourceVersion || reads != 2 || checks != 3 || observations != 2 || approvals != 2 || exclusions != 2 {
					t.Fatalf("invalid dispatch: binding=%v version=%q reads=%d checks=%d observations=%d approvals=%d exclusions=%d", got, version, reads, checks, observations, approvals, exclusions)
				}
				if tc.name == "dispatch-error" {
					return unknown
				}
				return nil
			}
			switch tc.name {
			case "nil-owner":
				owner = nil
			case "nil-observation":
				observe = nil
			case "nil-dispatch":
				dispatch = nil
			case "nil-approval":
				guards.approval = nil
			case "nil-exclusion":
				guards.exclusion = nil
			}
			err = handoffOfflineRestore(ctx, cl.CoreV1(), owner, observe, guards, dispatch)
			for _, a := range cl.Actions() {
				if a.GetVerb() != "get" {
					t.Fatalf("unexpected action %s", a.GetVerb())
				}
			}
			wantCalls := 0
			if tc.name == "exact" || tc.name == "dispatch-error" {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Fatalf("got %d dispatches, want %d (err=%v)", calls, wantCalls, err)
			}
			if tc.name == "missing-volume" {
				if !apierrors.IsNotFound(err) || err.Error() != tc.cause.Error() {
					t.Fatalf("expected missing volume, got %v", err)
				}
			} else if tc.reason != "" {
				if err == nil || err.Error() != tc.reason {
					t.Fatalf("got %v, want %q", err, tc.reason)
				}
			} else if !errors.Is(err, tc.cause) {
				t.Fatalf("got %v, want %v", err, tc.cause)
			}
		})
	}
}
