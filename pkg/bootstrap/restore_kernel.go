// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"

	"k8s.io/client-go/kubernetes"
)

// KernelRestore pins one protected attempt against a disposable replacement.
// Stopped is the original serving PVC. Copy, Pinned and Measured are staged
// store roots. The replacement must already have an empty writable kernel directory.
type KernelRestore struct {
	Target                                             FreshFleetTarget
	ReceiptUID, ClaimUID, MarkerUID, VolumeUID, Handle string
	Manifest, Targets                                  [32]byte
	Image, Secret, SecretUID, MarkerVersion            string
	Stopped, Copy, Pinned, Measured                    string
	MaxBytes                                           int32
}

type KernelRestoreObservation struct {
	InstallationID, VolumeUID, ClaimUID, Driver, Handle string
	Manifest, Targets                                   [32]byte
}

type KernelRestoreExclusion struct {
	TrafficAndWritersExcluded, SourceStopped, SourceDetached bool
	SourceReadOnly, CopyReadOnly                             bool
	NoConsumerPods, ReplacementFresh, ReplacementDetached    bool
}

// KernelRestoreAuthority is supplied by the protected supervisor. Fence must
// continuously protect the staged claims, Secret, marker and writer exclusion
// through pod removal. Owner revalidates the retained receipt and job scope.
// Approval rereads authorization and the independently published latest digest.
// Observe remeasures the stopped stores and entire mapping independently.
// Exclusion requires positive live evidence. Never replay cached observations.
type KernelRestoreAuthority struct {
	Fence     func(context.Context) error
	Owner     func(context.Context) (KernelRestore, error)
	Approval  func(context.Context) (KernelRestore, [32]byte, error)
	Observe   func(context.Context) (KernelRestoreObservation, error)
	Exclusion func(context.Context, KernelRestore) (KernelRestoreExclusion, error)
}

// RestoreKernelOffline dispatches once. It never establishes the marker or
// starts Kernel. Reconcile an uncertain outcome offline, never retry the target.
func RestoreKernelOffline(ctx context.Context, client kubernetes.Interface, plan KernelRestore, auth KernelRestoreAuthority) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a := plan.Target.install()
	if _, ok := ctx.Deadline(); !ok || client == nil || !a.validFreshTarget() || auth.Fence == nil ||
		auth.Owner == nil || auth.Approval == nil || auth.Observe == nil || auth.Exclusion == nil {
		return errors.New("missing protected restore authority")
	}
	if err := auth.Fence(ctx); err != nil {
		return err
	}
	a.client, a.fence = client, auth.Fence
	a.target.receiptUID, a.target.claimUID, a.target.markerUID = plan.ReceiptUID, plan.ClaimUID, plan.MarkerUID
	a.target.volumeUID, a.target.handle = plan.VolumeUID, plan.Handle
	binding := func(current KernelRestore, err error) (restoreBinding, error) {
		if err != nil {
			return restoreBinding{}, err
		}
		if current != plan {
			return restoreBinding{}, errors.New("protected restore plan changed")
		}
		return restoreBinding{receipt: a.target, manifest: plan.Manifest, targets: plan.Targets}, nil
	}
	owner := func() (restoreBinding, error) { return binding(auth.Owner(ctx)) }
	observe := func() (restoreObservation, error) {
		o, err := auth.Observe(ctx)
		return restoreObservation{o.InstallationID, o.VolumeUID, o.ClaimUID, o.Driver, o.Handle, o.Manifest, o.Targets}, err
	}
	guards := restoreGuards{
		approval: func() (restoreBinding, [32]byte, error) {
			current, latest, err := auth.Approval(ctx)
			b, err := binding(current, err)
			return b, latest, err
		},
		exclusion: func(restoreBinding) (restoreExclusion, error) {
			e, err := auth.Exclusion(ctx, plan)
			return restoreExclusion{e.TrafficAndWritersExcluded, e.SourceStopped, e.SourceDetached,
				e.SourceReadOnly, e.CopyReadOnly, e.NoConsumerPods, e.ReplacementFresh, e.ReplacementDetached}, err
		},
	}
	in := restorePodInputs{plan.Image, plan.Secret, plan.SecretUID, plan.MarkerVersion,
		plan.Stopped, plan.Copy, plan.Pinned, plan.Measured, plan.MaxBytes}
	return a.restoreOffline(ctx, in, owner, observe, guards)
}
