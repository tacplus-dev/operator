// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/utils/ptr"
)

// BindRestoreReplacement runs only the fresh claim and non-mounting consumer
// after the supervisor's CheckFreshFleet. Keep the target fenced for review.
// Never adopt an existing claim or retry an uncertain attempt.
func BindRestoreReplacement(ctx context.Context, client kubernetes.Interface, md metadata.Interface, source []byte,
	target FreshFleetTarget, fence func(context.Context) error) (RestoreStage, error) {
	a := target.install()
	a.client, a.fence = client, fence
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil || !a.validFreshTarget() || fence == nil {
		return RestoreStage{}, errors.New("missing protected replacement authority")
	}
	if err := fence(ctx); err != nil {
		return RestoreStage{}, err
	}
	if err := a.preflight(ctx, md); err != nil {
		return RestoreStage{}, err
	}
	if _, _, err := a.unboundSource(source); err != nil {
		return RestoreStage{}, err
	}
	if _, err := a.configureBinder(source); err != nil {
		return RestoreStage{}, err
	}
	r, err := a.claim(ctx)
	if err != nil {
		return RestoreStage{}, err
	}
	check := func() error { return a.checkReplacement(ctx, md, r) }
	i := kernelInstaller{client: client, bind: a.bind}
	if err := i.bindDelayed(ctx, r, check); err != nil {
		return RestoreStage{}, err
	}
	pv, err := kernelVolume(ctx, client.CoreV1(), r.namespace, r.installation, r.claimUID)
	if err != nil {
		return RestoreStage{}, err
	}
	if ptr.Deref(pv.Spec.VolumeMode, core.PersistentVolumeFilesystem) != core.PersistentVolumeFilesystem {
		return RestoreStage{}, errors.New("expected replacement filesystem")
	}
	r.volumeUID, r.handle = string(pv.UID), pv.Spec.CSI.VolumeHandle
	if _, err := a.detached(ctx, r); err != nil {
		return RestoreStage{}, err
	}
	if err := check(); err != nil {
		return RestoreStage{}, err
	}
	return RestoreStage{r.claimUID, r.volumeUID, r.handle}, nil
}

func (a cloudInstall) checkReplacement(ctx context.Context, md metadata.Interface, r kernelReceipt) error {
	if err := a.checkFresh(ctx); err != nil {
		return err
	}
	if err := errors.Join(a.writerInventory(ctx, md, false)...); err != nil {
		return err
	}
	claims, err := a.client.CoreV1().PersistentVolumeClaims(r.namespace).List(ctx, metav1.ListOptions{Limit: 2})
	if err != nil || claims.Continue != "" || len(claims.Items) != 1 ||
		claims.Items[0].Name != "data-kernel-0" || claims.Items[0].Namespace != r.namespace ||
		!freshKernelClaim(&claims.Items[0], r.claimUID) {
		return errors.New("cannot confirm sole replacement claim")
	}
	return a.check(ctx)
}

// ValidReplacementHelper checks the same image pin at preparation and consumption.
func ValidReplacementHelper(image string) bool { return pinnedImage.MatchString(image) }

// PrepareRestoreReplacement starts from fresh pins, never a previous bind.
// The supervisor keeps exclusive ownership through both mounts and retention.
// The record is evidence for mapping review only. It cannot authorize restore.
func PrepareRestoreReplacement(ctx context.Context, client kubernetes.Interface, md metadata.Interface, source []byte,
	target FreshFleetTarget, image string, fence func(context.Context) error, retain func(RestoreStage) error) error {
	if !ValidReplacementHelper(image) || retain == nil {
		return errors.New("expected pinned replacement helper and retention")
	}
	stage, err := BindRestoreReplacement(ctx, client, md, source, target, fence)
	if err != nil {
		return err
	}
	a := target.install()
	a.client, a.fence = client, fence
	r := a.target
	r.claimUID, r.volumeUID, r.handle = stage.ClaimUID, stage.VolumeUID, stage.Handle
	check := func() error {
		if err := a.checkReplacement(ctx, md, r); err != nil {
			return err
		}
		name, err := a.detached(ctx, r)
		if err != nil {
			return err
		}
		// Reject a second PV exposing the same physical disk before mounting it.
		all, err := client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
		if err != nil || all.Continue != "" {
			return errors.New("incomplete replacement volume inventory")
		}
		found := false
		for i := range all.Items {
			v := &all.Items[i]
			c := v.Spec.CSI
			if c == nil || c.Driver != r.driver || c.VolumeHandle != r.handle {
				continue
			}
			if found || v.Name != name || !r.matches(v) || v.DeletionTimestamp != nil || v.Status.Phase != core.VolumeBound || c.ReadOnly ||
				ptr.Deref(v.Spec.VolumeMode, core.PersistentVolumeFilesystem) != core.PersistentVolumeFilesystem {
				return errors.New("aliased or changed replacement volume")
			}
			found = true
		}
		if !found {
			return errors.New("missing replacement volume")
		}
		return a.check(ctx)
	}
	for _, phase := range []string{"replacement-create", "replacement-verify"} {
		if err := check(); err != nil {
			return err
		}
		if _, err := a.runPod(ctx, r, image, phase, ""); err != nil {
			return err
		}
	}
	if err := check(); err != nil {
		return err
	}
	if err := retain(stage); err != nil {
		return err
	}
	return check()
}
