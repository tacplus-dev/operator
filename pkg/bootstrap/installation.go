// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	typed "k8s.io/client-go/kubernetes/typed/core/v1"
)

var installationUUID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

func validInstallationID(s string) bool {
	return installationUUID.MatchString(s) && s != "00000000-0000-0000-0000-000000000000"
}

func validMarkerObject(cm *corev1.ConfigMap, ns string) bool {
	return cm != nil && cm.Name == "kernel-installation" && cm.Namespace == ns &&
		cm.UID != "" && cm.ResourceVersion != "" && cm.DeletionTimestamp == nil &&
		len(cm.OwnerReferences) == 0 && (cm.Immutable == nil || !*cm.Immutable) &&
		len(cm.Data) == 1 && len(cm.BinaryData) == 0
}

// initializeKernelMarker is restricted to a fresh install. The caller supplies the
// UID from its successful PVC Create and proves both fresh provisioning and
// driver support for exclusive attachment. Before scheduling the first pod,
// exclude stale markers. Neither absence nor AlreadyExists proves ownership.
// An uncertain Create needs owner investigation. Never infer a UID by name.
func initializeKernelMarker(ctx context.Context, c typed.CoreV1Interface, want kernelReceipt) (string, error) {
	pv, err := kernelVolume(ctx, c, want.namespace, want.installation, want.claimUID)
	if err != nil {
		return "", err
	}
	if !want.matches(pv) {
		return "", errors.New("kernel storage changed after staging")
	}
	raw, err := markerDocument(want.installation, want.volumeUID, "initializing")
	if err != nil {
		return "", err
	}
	ns := want.namespace
	created, err := c.ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kernel-installation", Namespace: ns},
		Data:       map[string]string{"marker.json": raw},
	}, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	if !validMarkerObject(created, ns) || created.Data["marker.json"] != raw {
		return "", errors.New("missing or changed installation marker Create identity")
	}
	return string(created.UID), nil
}

var errAwaitKernelBinding = errors.New("waiting for kernel claim binding")

func freshKernelClaim(pvc *corev1.PersistentVolumeClaim, createdUID string) bool {
	return string(pvc.UID) == createdUID && pvc.DeletionTimestamp == nil &&
		pvc.Spec.DataSource == nil && pvc.Spec.DataSourceRef == nil && exclusive(pvc.Spec.AccessModes)
}

func kernelVolume(ctx context.Context, c typed.CoreV1Interface, ns, id, createdUID string) (*corev1.PersistentVolume, error) {
	if ns == "" || !validInstallationID(id) || createdUID == "" {
		return nil, errors.New("missing or invalid installation identity")
	}
	pvc, err := c.PersistentVolumeClaims(ns).Get(ctx, "data-kernel-0", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if !freshKernelClaim(pvc, createdUID) {
		return nil, errors.New("expected a fresh exclusive kernel claim")
	}
	// Delayed binding may require scheduling a non-writing consumer first.
	if pvc.Status.Phase == corev1.ClaimPending {
		return nil, errAwaitKernelBinding
	}
	if pvc.Status.Phase != corev1.ClaimBound || pvc.Spec.VolumeName == "" {
		return nil, errors.New("expected a bound kernel claim")
	}
	pv, err := c.PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	csi := pv.Spec.CSI
	if csi == nil || csi.Driver == "" || csi.VolumeHandle == "" || csi.ReadOnly {
		return nil, errors.New("expected writable CSI storage for kernel")
	}
	ref := pv.Spec.ClaimRef
	if pv.DeletionTimestamp != nil || pv.Status.Phase != corev1.VolumeBound || ref == nil ||
		ref.Namespace != ns || ref.Name != pvc.Name || ref.UID != pvc.UID ||
		!validInstallationID(string(pv.UID)) || !exclusive(pv.Spec.AccessModes) {
		return nil, errors.New("kernel volume does not match the fresh claim")
	}

	return pv, nil
}

func markerDocument(id, volume, phase string) (string, error) {
	raw, err := json.Marshal(struct {
		Version        int    `json:"version"`
		Phase          string `json:"phase"`
		InstallationID string `json:"installation_id"`
		VolumeID       string `json:"volume_id"`
	}{1, phase, id, volume})

	return string(raw), err
}

func exclusive(modes []corev1.PersistentVolumeAccessMode) bool {
	return len(modes) == 1 && modes[0] == corev1.ReadWriteOncePod
}

// The actual identifiers must come from a verified durable KernelDiskState,
// independently of the marker and installer inputs.
type kernelSnapshotIdentity struct {
	installationID string
	volumeID       string
}

// kernelReceipt contains only the immutable owner-approved installation binding.
// Never derive it from the marker or an existing workload during recovery.
type kernelReceipt struct {
	receiptUID, cluster, namespace, namespaceUID, installation string
	claimUID, markerUID, volumeUID, driver, handle             string
}

func (r kernelReceipt) matches(pv *corev1.PersistentVolume) bool {
	return string(pv.UID) == r.volumeUID && pv.Spec.CSI.Driver == r.driver && pv.Spec.CSI.VolumeHandle == r.handle
}

// The owner must continuously exclude writers and traffic through the final CAS.
// owner revalidates that exclusion, the cluster, namespace UID and the pinned
// receipt on every call. read verifies the offline snapshot and returns only
// after detaching. Neither callback may reuse evidence from an earlier attempt.
func establishKernelMarker(ctx context.Context, c typed.CoreV1Interface, want kernelReceipt,
	owner func() (kernelReceipt, error), initialize func() error, read func() (kernelSnapshotIdentity, error)) error {
	if owner == nil || read == nil || want.receiptUID == "" || want.cluster == "" || want.namespaceUID == "" || want.markerUID == "" || !validInstallationID(want.volumeUID) {
		return errors.New("missing installation owner or evidence")
	}
	checkOwner := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		actual, err := owner()
		if err != nil {
			return err
		}
		if actual != want {
			return errors.New("installation receipt changed")
		}
		return ctx.Err()
	}
	// Storage and marker reads can outlive an ownership change. Finish
	// each check with the independent owner before proceeding.
	checkBinding := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		pv, err := kernelVolume(ctx, c, want.namespace, want.installation, want.claimUID)
		if errors.Is(err, errAwaitKernelBinding) {
			return errors.New("owner receipt requires a bound kernel claim")
		}
		if err != nil {
			return err
		}
		if !want.matches(pv) {
			return errors.New("kernel storage does not match owner receipt")
		}
		return checkOwner()
	}
	if err := checkOwner(); err != nil {
		return err
	}
	markers := c.ConfigMaps(want.namespace)
	cm, err := markers.Get(ctx, "kernel-installation", metav1.GetOptions{})
	if err != nil {
		return err
	}
	if !validMarkerObject(cm, want.namespace) || string(cm.UID) != want.markerUID {
		return errors.New("unexpected installation marker metadata")
	}
	pending, err := markerDocument(want.installation, want.volumeUID, "initializing")
	if err != nil {
		return err
	}
	established, err := markerDocument(want.installation, want.volumeUID, "established")
	if err != nil {
		return err
	}
	raw := cm.Data["marker.json"]
	if raw != pending && raw != established {
		return errors.New("unexpected installation document")
	}
	if err := checkBinding(); err != nil {
		return err
	}
	unchanged := func() error {
		current, err := markers.Get(ctx, "kernel-installation", metav1.GetOptions{})
		if err != nil {
			return err
		}
		if !validMarkerObject(current, want.namespace) || current.UID != cm.UID || current.ResourceVersion != cm.ResourceVersion || current.Data["marker.json"] != raw {
			return errors.New("kernel installation marker changed")
		}
		return checkBinding()
	}
	// A nil initializer permits only offline verification of an already stopped
	// disk. Never initialize an established installation, even after a lost CAS.
	if raw == pending && initialize != nil {
		if err := initialize(); err != nil {
			return err
		}
		if err := unchanged(); err != nil {
			return err
		}
	}
	snapshot, err := read()
	if err != nil {
		return err
	}
	if snapshot.installationID != want.installation || snapshot.volumeID != want.volumeUID {
		return errors.New("stopped kernel binding mismatch")
	}
	if raw == established {
		return unchanged()
	}
	if err := checkBinding(); err != nil {
		return err
	}
	// An uncertain write requires fresh evidence, never an automatic retry.
	cm.Data["marker.json"] = established
	updated, err := markers.Update(ctx, cm, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	if !validMarkerObject(updated, want.namespace) || string(updated.UID) != want.markerUID || updated.Data["marker.json"] != established {
		return errors.New("missing or changed marker after promotion")
	}
	// A successful write can race owner loss. On doubt, return for
	// reconciliation. A retry verifies the established disk without init.
	return checkBinding()
}
