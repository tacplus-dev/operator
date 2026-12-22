// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"sync"
	"time"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/tacplus-dev/operator/internal/retention"
	"github.com/tacplus-dev/operator/pkg/bootstrap"
)

var errRefused = errors.New("fresh installation authority refused; keep the namespace fenced and reconcile")

// authority is the protected job's bootstrap.FreshFleetAuthority for one
// installation. It reads with the job's own client, outside the installer's
// fenced transport. Any refusal is final: every later call refuses, so an
// ambiguous step is never retried by this process. It writes one line per
// decision to log, with static reasons and UIDs only.
type authority struct {
	mu                 sync.Mutex
	p                  pins
	kube               kubernetes.Interface
	record             retention.Target
	log                io.Writer
	failed, helm       bool
	receiptUID, digest string
}

func newAuthority(p pins, kube kubernetes.Interface, record retention.Target, log io.Writer) *authority {
	return &authority{p: p, kube: kube, record: record, log: log}
}

func (a *authority) fleet() bootstrap.FreshFleetAuthority {
	return bootstrap.FreshFleetAuthority{Fence: a.Fence, Retain: a.Retain, BeforeHelm: a.BeforeHelm}
}

// latch reports the first refusal and keeps refusing after it.
func (a *authority) latch(stage string, err error) error {
	if err == nil {
		return nil
	}
	if !a.failed {
		fmt.Fprintf(a.log, "FAIL %s: %v\n", stage, err)
	}
	a.failed = true
	return errRefused
}

// Fence holds while the job's deadline has not passed and no Helm history of
// the legacy schematic-operator release appears in the namespace. It never
// looks at the schematic release, which the installer itself creates; the
// library checks that release's absence up to BeforeHelm.
func (a *authority) Fence(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.latch("fence", a.fence(ctx))
}

func (a *authority) fence(ctx context.Context) error {
	if a.failed {
		return errRefused
	}
	if _, bounded := ctx.Deadline(); !bounded {
		return errors.New("no job deadline")
	}
	// The library also calls with contexts that outlive the run, to clean up. The job's own deadline decides.
	if ctx.Err() != nil || !time.Now().Before(a.p.deadlineAt) {
		return errors.New("job deadline passed or run cancelled")
	}
	// Helm keeps release history in Secrets or ConfigMaps labelled owner=helm and name=<release>.
	opts := meta.ListOptions{LabelSelector: "owner=helm,name=schematic-operator", Limit: 1}
	secrets, err := a.kube.CoreV1().Secrets(a.p.Namespace).List(ctx, opts)
	if err != nil {
		return errors.New("cannot list Helm release Secrets")
	}
	configs, err := a.kube.CoreV1().ConfigMaps(a.p.Namespace).List(ctx, opts)
	if err != nil {
		return errors.New("cannot list Helm release ConfigMaps")
	}
	if len(secrets.Items) != 0 || secrets.Continue != "" || len(configs.Items) != 0 || configs.Continue != "" {
		return errors.New("schematic-operator Helm history present")
	}
	if ctx.Err() != nil || !time.Now().Before(a.p.deadlineAt) {
		return errors.New("job deadline passed or run cancelled")
	}
	return nil
}

// Retain re-reads the receipt the installer just created, requires it to be
// immutable and to carry the pinned identities, then writes the create-only
// record outside the cluster and reads it back. It runs once.
func (a *authority) Retain(ctx context.Context, receiptUID, digest string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	stage := "retain receipt_uid=" + printable(receiptUID)
	if a.failed || a.receiptUID != "" || a.helm {
		return a.latch(stage, errors.New("not the first step after the receipt"))
	}
	if err := a.fence(ctx); err != nil {
		return a.latch(stage, err)
	}
	r, err := a.kube.CoreV1().ConfigMaps(a.p.OwnerNamespace).Get(ctx, bootstrap.FreshReceiptName, meta.GetOptions{})
	if err != nil || !a.pinnedReceipt(r, receiptUID, digest) {
		return a.latch(stage, errors.New("receipt is not the immutable pinned receipt"))
	}
	o, err := a.record.Location()
	if err != nil {
		return a.latch(stage, err)
	}
	if err := a.record.Retain(ctx, receiptUID, digest); err != nil {
		// The record may exist or not. Name it for the reconcile job.
		return a.latch(stage, fmt.Errorf("%w record=gs://%s/%s", err, o.Bucket, o.Name))
	}
	a.receiptUID, a.digest = receiptUID, digest
	fmt.Fprintf(a.log, "PASS retain receipt_uid=%s config_sha256=%s record=gs://%s/%s\n", receiptUID, digest, o.Bucket, o.Name)
	return nil
}

// pinnedReceipt accepts only the immutable receipt with exactly the
// installer's keys: pinned values equal, the storage identities present.
func (a *authority) pinnedReceipt(r *core.ConfigMap, receiptUID, digest string) bool {
	p := a.p
	keys := bootstrap.FreshReceiptKeys()
	if receiptUID == "" || string(r.UID) != receiptUID || r.DeletionTimestamp != nil || !ptr.Deref(r.Immutable, false) ||
		len(r.OwnerReferences) != 0 || len(r.BinaryData) != 0 || len(r.Data) != len(keys) {
		return false
	}
	for _, key := range keys {
		if r.Data[key] == "" {
			return false
		}
	}
	for key, want := range map[string]string{
		"version": "1", "purpose": "disposable", "project_id": p.ProjectID, "pipeline_id": p.PipelineID,
		"cluster_uid": p.KubeSystemUID, "owner_namespace_uid": p.OwnerNamespaceUID, "namespace": p.Namespace, "namespace_uid": p.NamespaceUID,
		"installation_id": p.InstallationID, "claim_name": "data-kernel-0", "storage_class": p.StorageClass, "driver": p.Driver,
		"config_sha256": digest,
	} {
		if r.Data[key] != want {
			return false
		}
	}
	return true
}

// BeforeHelm runs once, for the retained receipt, and confirms the
// established installation before any Helm write. No admission transition.
func (a *authority) BeforeHelm(ctx context.Context, receiptUID, digest string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	stage := "before-helm receipt_uid=" + printable(receiptUID)
	if a.failed || a.helm || a.receiptUID == "" || receiptUID != a.receiptUID || digest != a.digest {
		return a.latch(stage, errors.New("not the retained receipt and digest"))
	}
	if err := a.fence(ctx); err != nil {
		return a.latch(stage, err)
	}
	if err := a.established(ctx); err != nil {
		return a.latch(stage, err)
	}
	a.helm = true
	fmt.Fprintf(a.log, "PASS before-helm receipt_uid=%s\n", receiptUID)
	return nil
}

// confirms reports whether this authority passed BeforeHelm for exactly the
// installation the library returned, and has refused nothing.
func (a *authority) confirms(receiptUID, digest string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.failed && a.helm && receiptUID == a.receiptUID && digest == a.digest
}

// printable keeps the job log to UIDs: anything else is not echoed.
func printable(id string) string {
	if uuidPattern.MatchString(id) {
		return id
	}
	return "(not a UID)"
}

func exclusive(m []core.PersistentVolumeAccessMode) bool {
	return len(m) == 1 && m[0] == core.ReadWriteOncePod
}

// established re-reads the evidence under the job's identity: the immutable
// receipt, the RWOP claim bound to a Delete PV on the pinned driver, the
// established marker, the receipt fields equal to what is live, and the
// retained record. The Operator's stopped-disk verifier and detach checks
// have already run before this callback.
func (a *authority) established(ctx context.Context) error {
	t := a.p
	api := a.kube.CoreV1()
	r, err := api.ConfigMaps(t.OwnerNamespace).Get(ctx, bootstrap.FreshReceiptName, meta.GetOptions{})
	if err != nil || string(r.UID) != a.receiptUID || r.DeletionTimestamp != nil || !ptr.Deref(r.Immutable, false) ||
		len(r.OwnerReferences) != 0 || len(r.BinaryData) != 0 {
		return errors.New("receipt changed")
	}
	claim, err := api.PersistentVolumeClaims(t.Namespace).Get(ctx, "data-kernel-0", meta.GetOptions{})
	if err != nil || claim.UID == "" || claim.DeletionTimestamp != nil || claim.Status.Phase != core.ClaimBound ||
		claim.Spec.DataSource != nil || claim.Spec.DataSourceRef != nil || !exclusive(claim.Spec.AccessModes) ||
		ptr.Deref(claim.Spec.StorageClassName, "") != t.StorageClass || claim.Spec.VolumeName == "" {
		return errors.New("claim is not a fresh bound exclusive claim of the pinned class")
	}
	pv, err := api.PersistentVolumes().Get(ctx, claim.Spec.VolumeName, meta.GetOptions{})
	if err != nil || pv.UID == "" || pv.DeletionTimestamp != nil || pv.Status.Phase != core.VolumeBound ||
		pv.Spec.StorageClassName != t.StorageClass || !exclusive(pv.Spec.AccessModes) || pv.Spec.PersistentVolumeReclaimPolicy != core.PersistentVolumeReclaimDelete {
		return errors.New("volume is not a bound exclusive Delete volume of the pinned class")
	}
	ref, csi := pv.Spec.ClaimRef, pv.Spec.CSI
	if ref == nil || ref.UID != claim.UID || ref.Name != claim.Name || ref.Namespace != t.Namespace ||
		csi == nil || csi.Driver != t.Driver || csi.VolumeHandle == "" || csi.ReadOnly {
		return errors.New("volume is not bound to the claim on the pinned driver")
	}
	marker, merr := bootstrap.EstablishedMarker(t.InstallationID, string(pv.UID))
	m, err := api.ConfigMaps(t.Namespace).Get(ctx, "kernel-installation", meta.GetOptions{})
	if err != nil || merr != nil || marker == "" || m.UID == "" || m.DeletionTimestamp != nil || len(m.OwnerReferences) != 0 || len(m.BinaryData) != 0 ||
		len(m.Data) != 1 || m.Data["marker.json"] != marker {
		return errors.New("marker is not established for this installation and volume")
	}
	expected := map[string]string{
		"version": "1", "purpose": "disposable", "project_id": t.ProjectID, "pipeline_id": t.PipelineID,
		"cluster_uid": t.KubeSystemUID, "owner_namespace_uid": t.OwnerNamespaceUID, "namespace": t.Namespace, "namespace_uid": t.NamespaceUID,
		"installation_id": t.InstallationID, "claim_name": claim.Name, "claim_uid": string(claim.UID),
		"volume_name": pv.Name, "volume_uid": string(pv.UID), "storage_class": t.StorageClass, "driver": t.Driver,
		"handle": csi.VolumeHandle, "marker_uid": string(m.UID), "config_sha256": a.digest,
	}
	if !maps.Equal(expected, r.Data) {
		return errors.New("receipt does not match the live claim, volume and marker")
	}
	return a.record.Verify(ctx, a.receiptUID, a.digest)
}
