// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"encoding/hex"
	"errors"
	"strconv"

	"github.com/tacplus-dev/operator/pkg/helm"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// The owner must verify and fence these staged claims and the immutable
// config/marker Secret against replacement or mutation through pod removal.
type restorePodInputs struct {
	image, secret, secretUID, markerVersion string
	stopped, copy, pinned, measured         string
	maxBytes                                int32
}

func (a cloudInstall) restoreOffline(ctx context.Context, in restorePodInputs, owner func() (restoreBinding, error),
	observe func() (restoreObservation, error), guards restoreGuards) error {
	return handoffOfflineRestore(ctx, a.client.CoreV1(), owner, observe, guards, func(b restoreBinding, version string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		r := b.receipt
		if a.target != r || a.fence == nil || version == "" || version != in.markerVersion ||
			!pinnedImage.MatchString(in.image) || in.maxBytes <= 0 || in.secret == "" || in.secretUID == "" {
			return errors.New("invalid offline restore inputs")
		}
		p := installPod(r.namespace, "restore", in.image, in.secret)
		c := &p.Spec.Containers[0]
		c.VolumeMounts[0].ReadOnly = false
		p.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly = false
		seen := map[string]bool{p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName: true}
		for _, root := range []struct{ name, claim string }{
			{"stopped", in.stopped}, {"copy", in.copy}, {"pinned", in.pinned}, {"measured", in.measured},
		} {
			if root.claim == "" || seen[root.claim] {
				return errors.New("expected distinct offline restore claims")
			}
			seen[root.claim] = true
			p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: root.name, VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: root.claim, ReadOnly: true},
			}})
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: root.name, MountPath: "/restore/" + root.name, ReadOnly: true})
		}
		c.Command = []string{"java", "-cp", "/app/kernel.jar", "com.github.tacplusdev.kernel.cluster.RestoreInstallation",
			"--config", "/etc/tacplus/bootstrap.yaml", "--stopped", "/restore/stopped/kernel", "--copy", "/restore/copy",
			"--replacement", helm.KernelDataMount + "/kernel", "--pinned", "/restore/pinned", "--measured", "/restore/measured",
			"--manifest-sha256", hex.EncodeToString(b.manifest[:]), "--targets-sha256", hex.EncodeToString(b.targets[:]),
			"--max-bytes", strconv.FormatInt(int64(in.maxBytes), 10)}
		raw, err := b.document()
		if err != nil {
			return err
		}
		s, err := a.client.CoreV1().Secrets(r.namespace).Get(ctx, in.secret, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if string(s.UID) != in.secretUID || !ptr.Deref(s.Immutable, false) || s.DeletionTimestamp != nil ||
			string(s.Data["marker.json"]) != raw || len(s.Data["bootstrap.yaml"]) == 0 {
			return errors.New("unexpected offline restore input")
		}
		if _, err := a.detached(ctx, r); err != nil {
			return err
		}
		_, err = a.runOfflinePod(ctx, r, "restore", p)
		return err
	})
}
