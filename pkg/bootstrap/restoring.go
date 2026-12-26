// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	typed "k8s.io/client-go/kubernetes/typed/core/v1"
)

// The receipt identifies the replacement Kernel claim, never the source PV.
// manifest pins the strict KernelBackupManifest payload. targets pins the
// approved mapping for the entire replacement set, including that claim.
type restoreBinding struct {
	receipt           kernelReceipt
	manifest, targets [32]byte
}

// A stopped-store verifier observes disk and storage facts, never the
// private receipt UID, authorization scope or marker identity.
type restoreObservation struct {
	installation, volumeUID, claimUID, driver, handle string
	manifest, targets                                 [32]byte
}

func (b restoreBinding) expected() restoreObservation {
	r := b.receipt
	return restoreObservation{r.installation, r.volumeUID, r.claimUID, r.driver, r.handle, b.manifest, b.targets}
}

func (b restoreBinding) document() (string, error) {
	r := b.receipt
	if r.receiptUID == "" || r.markerUID == "" {
		return "", errors.New("incomplete offline restore binding")
	}
	return b.markerDocument()
}

// The marker payload precedes both server-assigned ConfigMap identities.
func (b restoreBinding) markerDocument() (string, error) {
	r := b.receipt
	if r.cluster == "" || r.namespace == "" || r.namespaceUID == "" ||
		r.claimUID == "" || r.driver == "" || r.handle == "" ||
		!validInstallationID(r.installation) || !validInstallationID(r.volumeUID) ||
		b.manifest == [32]byte{} || b.targets == [32]byte{} {
		return "", errors.New("incomplete offline restore binding")
	}
	raw, err := json.Marshal(struct {
		Version        int    `json:"version"`
		Phase          string `json:"phase"`
		InstallationID string `json:"installation_id"`
		VolumeID       string `json:"volume_id"`
		Manifest       string `json:"manifest_sha256"`
		Targets        string `json:"targets_sha256"`
	}{1, "restoring", r.installation, r.volumeUID, hex.EncodeToString(b.manifest[:]), hex.EncodeToString(b.targets[:])})
	return string(raw), err
}

// The owner excludes traffic and writers continuously and revalidates its
// independent authorization on every call. observe must verify the immutable
// source and every stopped target independently of the marker and owner pins.
// A match only checks the retained marker. It never authorizes rebinding,
// establishing a disk, or starting a workload.
func verifyRestoringMarker(ctx context.Context, c typed.CoreV1Interface, owner func() (restoreBinding, error),
	observe func() (restoreObservation, error)) error {
	_, _, err := verifyRestoreEvidence(ctx, c, owner, observe)
	return err
}

func verifyRestoreEvidence(ctx context.Context, c typed.CoreV1Interface, owner func() (restoreBinding, error),
	observe func() (restoreObservation, error)) (restoreBinding, string, error) {
	if c == nil || owner == nil || observe == nil {
		return restoreBinding{}, "", errors.New("missing offline restore evidence")
	}
	if err := ctx.Err(); err != nil {
		return restoreBinding{}, "", err
	}
	want, err := owner()
	if err != nil {
		return restoreBinding{}, "", err
	}
	raw, err := want.document()
	if err != nil {
		return restoreBinding{}, "", err
	}
	if err := want.checkObservation(observe); err != nil {
		return restoreBinding{}, "", err
	}
	r := want.receipt
	cm, err := c.ConfigMaps(r.namespace).Get(ctx, "kernel-installation", metav1.GetOptions{})
	if err != nil {
		return restoreBinding{}, "", err
	}
	if !validMarkerObject(cm, r.namespace) || string(cm.UID) != r.markerUID || cm.Data["marker.json"] != raw {
		return restoreBinding{}, "", errors.New("unexpected offline restoring marker")
	}
	if err := want.checkOwner(ctx, owner); err != nil {
		return restoreBinding{}, "", err
	}
	return want, cm.ResourceVersion, nil
}

func (want restoreBinding) checkOwner(ctx context.Context, owner func() (restoreBinding, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := owner()
	if err != nil {
		return err
	}
	if current != want {
		return errors.New("offline restore authorization changed")
	}
	return ctx.Err()
}

func (want restoreBinding) checkObservation(observe func() (restoreObservation, error)) error {
	got, err := observe()
	if err != nil {
		return err
	}
	if got != want.expected() {
		return errors.New("offline restore evidence mismatch")
	}
	return nil
}

// Require affirmative evidence. An unavailable inventory is not an empty one.
type restoreExclusion struct {
	trafficAndWritersExcluded, sourceStopped, sourceDetached bool
	sourceReadOnly, copyReadOnly                             bool
	noConsumerPods, replacementFresh, replacementDetached    bool
}

type restoreGuards struct {
	// Read the currently effective pipeline approval and independent latest
	// publication digest. Expired or revoked approval must return an error.
	approval  func() (restoreBinding, [32]byte, error)
	exclusion func(restoreBinding) (restoreExclusion, error)
}

func (g restoreGuards) check(want restoreBinding) error {
	approved, latest, err := g.approval()
	if err != nil {
		return err
	}
	if approved != want || latest != want.manifest {
		return errors.New("offline restore approval or publication is not current")
	}
	state, err := g.exclusion(want)
	if err != nil {
		return err
	}
	if !state.trafficAndWritersExcluded || !state.sourceStopped || !state.sourceDetached ||
		!state.sourceReadOnly || !state.copyReadOnly || !state.noConsumerPods || !state.replacementFresh || !state.replacementDetached {
		return errors.New("offline restore exclusion not confirmed")
	}
	return nil
}

// The caller must hold continuous exclusion through dispatch. The version
// pins the retained marker alongside its UID in the receipt. Never retry.
func handoffOfflineRestore(ctx context.Context, c typed.CoreV1Interface, owner func() (restoreBinding, error),
	observe func() (restoreObservation, error), guards restoreGuards, dispatch func(restoreBinding, string) error) error {
	if dispatch == nil {
		return errors.New("missing offline restore dispatch")
	}
	if guards.approval == nil || guards.exclusion == nil {
		return errors.New("missing offline restore guards")
	}
	want, version, err := verifyRestoreEvidence(ctx, c, owner, observe)
	if err != nil {
		return err
	}
	if err := guards.check(want); err != nil {
		return err
	}
	r := want.receipt
	pv, err := kernelVolume(ctx, c, r.namespace, r.installation, r.claimUID)
	if err != nil {
		return err
	}
	if !r.matches(pv) {
		return errors.New("kernel storage does not match owner receipt")
	}
	cm, err := c.ConfigMaps(r.namespace).Get(ctx, "kernel-installation", metav1.GetOptions{})
	if err != nil {
		return err
	}
	raw, err := want.document()
	if err != nil {
		return err
	}
	if !validMarkerObject(cm, r.namespace) || string(cm.UID) != r.markerUID || cm.ResourceVersion != version || cm.Data["marker.json"] != raw {
		return errors.New("offline restoring marker changed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := want.checkObservation(observe); err != nil {
		return err
	}
	if err := guards.check(want); err != nil {
		return err
	}
	if err := want.checkOwner(ctx, owner); err != nil {
		return err
	}
	return dispatch(want, version)
}
