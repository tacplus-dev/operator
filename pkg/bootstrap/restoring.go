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
	if r.receiptUID == "" || r.cluster == "" || r.namespace == "" || r.namespaceUID == "" ||
		r.claimUID == "" || r.markerUID == "" || r.driver == "" || r.handle == "" ||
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
	if c == nil || owner == nil || observe == nil {
		return errors.New("missing offline restore evidence")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	want, err := owner()
	if err != nil {
		return err
	}
	raw, err := want.document()
	if err != nil {
		return err
	}
	got, err := observe()
	if err != nil {
		return err
	}
	if got != want.expected() {
		return errors.New("offline restore evidence mismatch")
	}
	r := want.receipt
	cm, err := c.ConfigMaps(r.namespace).Get(ctx, "kernel-installation", metav1.GetOptions{})
	if err != nil {
		return err
	}
	if !validMarkerObject(cm, r.namespace) || string(cm.UID) != r.markerUID || cm.Data["marker.json"] != raw {
		return errors.New("unexpected offline restoring marker")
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
