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
	check := func() error {
		if err := a.checkFresh(ctx); err != nil {
			return err
		}
		if err := errors.Join(a.writerInventory(ctx, md, false)...); err != nil {
			return err
		}
		claims, err := client.CoreV1().PersistentVolumeClaims(r.namespace).List(ctx, metav1.ListOptions{Limit: 2})
		if err != nil || claims.Continue != "" || len(claims.Items) != 1 ||
			claims.Items[0].Name != "data-kernel-0" || claims.Items[0].Namespace != r.namespace ||
			!freshKernelClaim(&claims.Items[0], r.claimUID) {
			return errors.New("cannot confirm sole replacement claim")
		}
		return a.check(ctx)
	}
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
