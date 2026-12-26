// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/utils/ptr"
)

// RestoreStage pins one expected read-only CSI binding on the target driver.
type RestoreStage struct {
	ClaimUID  string `json:"claim_uid"`
	VolumeUID string `json:"volume_uid"`
	Handle    string `json:"handle"`
}

// CheckKernelRestoreStorage reads a point-in-time inventory. It cannot
// measure disk contents, prove prior non-use or hold a continuous fence.
func CheckKernelRestoreStorage(ctx context.Context, client kubernetes.Interface, md metadata.Interface, plan KernelRestore, stages map[string]RestoreStage, digest string) error {
	a := plan.Target.install()
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil || client == nil || md == nil || !a.validFreshTarget() ||
		!pinnedImage.MatchString(plan.Image) || plan.MaxBytes <= 0 || len(stages) != 4 {
		return errors.New("invalid restore inventory request")
	}
	a.client = client
	r := a.target
	r.receiptUID, r.claimUID, r.markerUID = plan.ReceiptUID, plan.ClaimUID, plan.MarkerUID
	r.volumeUID, r.handle = plan.VolumeUID, plan.Handle
	raw, err := (restoreBinding{r, plan.Manifest, plan.Targets}).document()
	if err != nil {
		return err
	}
	if err := a.checkTarget(ctx, false); err != nil {
		return err
	}
	api := client.CoreV1()
	input := func() error {
		m, err := api.ConfigMaps(r.namespace).Get(ctx, "kernel-installation", meta.GetOptions{})
		if err != nil || !validMarkerObject(m, r.namespace) || string(m.UID) != r.markerUID || m.ResourceVersion != plan.MarkerVersion || m.Data["marker.json"] != raw {
			return errors.New("unexpected restoring marker")
		}
		s, err := api.Secrets(r.namespace).Get(ctx, plan.Secret, meta.GetOptions{})
		if err != nil || string(s.UID) != plan.SecretUID || !validRestoreInput(s, plan, raw, digest) {
			return errors.New("unexpected immutable restore input")
		}
		return ctx.Err()
	}
	if err := input(); err != nil {
		return err
	}
	if err := a.checkRestoreDisks(ctx, md, r, plan, stages); err != nil {
		return err
	}
	return input()
}

func (a cloudInstall) checkRestoreDisks(ctx context.Context, md metadata.Interface, r kernelReceipt, plan KernelRestore, stages map[string]RestoreStage) error {
	api := a.client.CoreV1()
	claim, err := api.PersistentVolumeClaims(r.namespace).Get(ctx, "data-kernel-0", meta.GetOptions{})
	if err != nil || !freshKernelClaim(claim, r.claimUID) || claim.Status.Phase != core.ClaimBound || ptr.Deref(claim.Spec.StorageClassName, "") != a.class || ptr.Deref(claim.Spec.VolumeMode, core.PersistentVolumeFilesystem) != core.PersistentVolumeFilesystem {
		return errors.New("unexpected replacement claim")
	}
	pv, err := kernelVolume(ctx, api, r.namespace, r.installation, r.claimUID)
	if err != nil || claim.Spec.VolumeName != pv.Name || !r.matches(pv) || pv.Spec.StorageClassName != a.class || pv.Spec.PersistentVolumeReclaimPolicy != core.PersistentVolumeReclaimDelete ||
		pv.Annotations["pv.kubernetes.io/provisioned-by"] != r.driver || ptr.Deref(pv.Spec.VolumeMode, core.PersistentVolumeFilesystem) != core.PersistentVolumeFilesystem {
		return errors.New("unexpected replacement volume")
	}
	volumes := map[string]string{pv.Name: r.handle}
	handles := map[string]string{r.handle: pv.Name}
	for _, name := range []string{plan.Stopped, plan.Copy, plan.Pinned, plan.Measured} {
		want := stages[name]
		if name == "" || name == "data-kernel-0" || want.ClaimUID == "" || want.VolumeUID == "" || want.Handle == "" || handles[want.Handle] != "" {
			return errors.New("missing or aliased restore stage")
		}
		c, err := api.PersistentVolumeClaims(r.namespace).Get(ctx, name, meta.GetOptions{})
		if err != nil || string(c.UID) != want.ClaimUID || c.DeletionTimestamp != nil || c.Status.Phase != core.ClaimBound ||
			c.Spec.VolumeName == "" || volumes[c.Spec.VolumeName] != "" || ptr.Deref(c.Spec.VolumeMode, core.PersistentVolumeFilesystem) != core.PersistentVolumeFilesystem {
			return errors.New("unexpected staged claim")
		}
		volumes[c.Spec.VolumeName] = want.Handle
		handles[want.Handle] = c.Spec.VolumeName
	}
	// A second PV can expose the same CSI disk in another namespace.
	all, err := api.PersistentVolumes().List(ctx, meta.ListOptions{})
	if err != nil || all.Continue != "" {
		return errors.New("incomplete volume inventory")
	}
	found := 0
	for i := range all.Items {
		v := &all.Items[i]
		csi := v.Spec.CSI
		if csi == nil || csi.Driver != r.driver || handles[csi.VolumeHandle] == "" {
			continue
		}
		if handles[csi.VolumeHandle] != v.Name || v.DeletionTimestamp != nil || v.Status.Phase != core.VolumeBound ||
			ptr.Deref(v.Spec.VolumeMode, core.PersistentVolumeFilesystem) != core.PersistentVolumeFilesystem {
			return errors.New("aliased or unavailable restore volume")
		}
		if v.Name == pv.Name {
			if v.UID != pv.UID || v.ResourceVersion != pv.ResourceVersion {
				return errors.New("replacement changed")
			}
		} else {
			ref := v.Spec.ClaimRef
			if ref == nil || ref.Namespace != r.namespace || !csi.ReadOnly ||
				stages[ref.Name] != (RestoreStage{string(ref.UID), string(v.UID), csi.VolumeHandle}) {
				return errors.New("unexpected staged volume binding")
			}
		}
		found++
	}
	if found != len(volumes) {
		return errors.New("missing restore volume")
	}
	if err := a.checkDetach(ctx, volumes); err != nil {
		return err
	}
	if err := errors.Join(a.writerInventory(ctx, md, false)...); err != nil {
		return err
	}
	return a.checkTarget(ctx, false)
}

func validRestoreInput(s *core.Secret, plan KernelRestore, raw, digest string) bool {
	return s.Name == plan.Secret && s.Namespace == plan.Target.Namespace && s.UID != "" && s.DeletionTimestamp == nil && len(s.OwnerReferences) == 0 &&
		ptr.Deref(s.Immutable, false) && len(s.Data) == 2 && string(s.Data["marker.json"]) == raw && len(s.Data["bootstrap.yaml"]) != 0 && configDigest(s.Data["bootstrap.yaml"]) == digest
}
