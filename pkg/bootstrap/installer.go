// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"

	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// The installer holds exclusive ownership across the entire operation. Each
// owner call verifies the cluster, namespace UID, fencing and durable evidence.
// No operation here starts the serving workload or admits traffic.
type kernelInstaller struct {
	client kubernetes.Interface
	owner  func() (kernelReceipt, error)
	// bind schedules only a non-writing consumer under the approved placement.
	// bind, initialize and verify return only after their pod stops and detaches.
	bind func(context.Context, kernelReceipt) error
	// stage pins and returns the exact private document, including the existing tenants.
	// record seals its binding outside the release and returns the Create UID.
	stage  func(context.Context, kernelReceipt) ([]byte, error)
	record func(context.Context, kernelReceipt) (string, error)
	// initialize uses only the pinned bootstrap. verify independently checks
	// the stopped disk against the expected cluster and marker, read-only.
	// Return only VerifyInstallation stdout, with an error on any nonzero
	// exit, incomplete read or uncertain detach.
	initialize func(context.Context, kernelReceipt) error
	verify     func(context.Context, kernelReceipt) ([]byte, error)
}

// start requires the owner's successful fresh PVC Create, never a claim found
// by name. The owner proves fresh provisioning and exclusive driver support.
// An uncertain write must be reconciled independently, never adopted on retry.
func (i kernelInstaller) start(ctx context.Context, fresh kernelReceipt) error {
	if i.client == nil || i.owner == nil || i.stage == nil || i.record == nil || i.initialize == nil || i.verify == nil {
		return errors.New("missing kernel installer operation")
	}
	if fresh.cluster == "" || fresh.namespace == "" || fresh.namespaceUID == "" || fresh.claimUID == "" ||
		!validInstallationID(fresh.installation) || fresh.driver == "" || fresh.volumeUID != "" ||
		fresh.handle != "" || fresh.markerUID != "" || fresh.receiptUID != "" {
		return errors.New("expected a fresh kernel claim")
	}
	c := i.client.CoreV1()
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		actual, err := i.owner()
		if err != nil {
			return err
		}
		if actual != fresh {
			return errors.New("fresh kernel claim ownership changed")
		}
		_, err = c.ConfigMaps(fresh.namespace).Get(ctx, "kernel-installation", metav1.GetOptions{})
		if err == nil {
			return errors.New("kernel installation marker already exists")
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
		return ctx.Err()
	}
	if err := check(); err != nil {
		return err
	}
	pv, err := kernelVolume(ctx, c, fresh.namespace, fresh.installation, fresh.claimUID)
	if errors.Is(err, errAwaitKernelBinding) {
		if err := i.bindDelayed(ctx, fresh, check); err != nil {
			return err
		}
		if err := check(); err != nil {
			return err
		}
		pv, err = kernelVolume(ctx, c, fresh.namespace, fresh.installation, fresh.claimUID)
	}
	if err != nil {
		return err
	}
	if pv.Spec.CSI.Driver != fresh.driver {
		return errors.New("unexpected kernel volume driver")
	}
	bound := fresh
	bound.volumeUID, bound.handle = string(pv.UID), pv.Spec.CSI.VolumeHandle
	data, err := i.stage(ctx, bound)
	if err != nil {
		return errors.New("unable to stage kernel deployment")
	}
	if err := validateUniConfigForInstallation(data, true, &bound); err != nil {
		// Rendering diagnostics can include values from the private document.
		return errors.New("staged deployment invalid or inconsistent with kernel receipt")
	}
	if err := check(); err != nil {
		return err
	}
	bound.markerUID, err = initializeKernelMarker(ctx, c, bound)
	if err != nil {
		return err
	}
	bound.receiptUID, err = i.record(ctx, bound)
	if err != nil {
		return err
	}
	return i.resume(ctx, bound)
}

func (i kernelInstaller) bindDelayed(ctx context.Context, fresh kernelReceipt, check func() error) error {
	pvc, err := i.client.CoreV1().PersistentVolumeClaims(fresh.namespace).Get(ctx, "data-kernel-0", metav1.GetOptions{})
	if err != nil {
		return err
	}
	if !freshKernelClaim(pvc, fresh.claimUID) || pvc.Status.Phase == corev1.ClaimLost {
		return errors.New("kernel claim changed before binding")
	}
	if pvc.Status.Phase != corev1.ClaimPending || pvc.Spec.VolumeName != "" || pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName == "" {
		return errAwaitKernelBinding
	}
	class, err := i.client.StorageV1().StorageClasses().Get(ctx, *pvc.Spec.StorageClassName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if class.Provisioner != fresh.driver || class.DeletionTimestamp != nil {
		return errors.New("unexpected kernel storage class")
	}
	if class.VolumeBindingMode == nil || *class.VolumeBindingMode != storagev1.VolumeBindingWaitForFirstConsumer || i.bind == nil {
		return errAwaitKernelBinding
	}
	if err := check(); err != nil {
		return err
	}
	return i.bind(ctx, fresh)
}

// resume accepts only a separately pinned immutable receipt. The marker, not
// receipt presence, decides whether initialization is still authorized.
func (i kernelInstaller) resume(ctx context.Context, want kernelReceipt) error {
	if i.client == nil || i.verify == nil || i.initialize == nil {
		return errors.New("missing kernel handoff operation")
	}
	return establishKernelMarker(ctx, i.client.CoreV1(), want, i.owner,
		func() error { return i.initialize(ctx, want) },
		func() (kernelSnapshotIdentity, error) {
			output, err := i.verify(ctx, want)
			if err != nil {
				return kernelSnapshotIdentity{}, errors.New("stopped kernel verification failed")
			}
			got, err := protoKernel.KernelInstallationFromJSONStrict(output)
			if err != nil || got == nil || protoKernel.ValidateKernelInstallation(got) != nil {
				return kernelSnapshotIdentity{}, errors.New("invalid stopped kernel verification output")
			}
			return kernelSnapshotIdentity{got.GetInstallationId(), got.GetVolumeId()}, nil
		})
}
