// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"errors"
	corev1 "k8s.io/api/core/v1"
	"maps"
	"reflect"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"strings"
	"time"

	"github.com/distribution/reference"
	"go.uber.org/zap"
	"helm.sh/helm/v3/pkg/action"

	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/releaseutil"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// RepairKernelImage runs the guarded one-shot repair with a direct client.
// No controller, cache, tenant directory or service config provider is started.
func RepairKernelImage(ctx context.Context, cfg *action.Configuration, kube client.Client, log *zap.Logger,
	ns string, version int, old, next string, verifyBinding func() error) error {
	if cfg == nil || cfg.Releases == nil || cfg.KubeClient == nil || kube == nil || log == nil {
		return errors.New("missing kernel repair dependencies")
	}
	r := &Reconciler{client: kube, log: log}
	return r.repairKernelImage(ctx, cfg, ns, version, old, next, verifyBinding)
}

// repairKernelImage takes the installed fresh fleet chart and
// approved same-line digests. The caller serializes the release and verifies
// installation and storage identity independently of the offline Kernel.
func (r *Reconciler) repairKernelImage(ctx context.Context, cfg *action.Configuration, ns string, version int, old, next string, verifyBinding func() error) error {
	prev, err := cfg.Releases.Last(releaseName)
	if err != nil {
		return err
	}
	observed := prev.Version
	resume := version > 0 && observed > version && observed-version < 10
	if resume {
		prev, err = cfg.Releases.Get(releaseName, version)
		if err != nil {
			return err
		}
	}
	ch := prev.Chart
	if ns == "" || prev.Namespace != ns || prev.Version != version || prev.Info == nil ||
		!revisionCompleted(prev) || (!resume && prev.Info.Status != release.StatusDeployed) || len(prev.Hooks) != 0 || ch == nil || ch.Metadata == nil ||
		ch.Metadata.Annotations["tacplus.dev/ownership"] != "fleet-v1" {
		return errors.New("expected current deployed fleet-only revision")
	}
	src, err := reference.ParseNamed(old)
	if err != nil || !isPinnedKernel(src) {
		return errors.New("expected pinned kernel image")
	}
	dst, err := reference.ParseNamed(next)
	if err != nil || !isPinnedKernel(dst) || src.Name() != dst.Name() || old == next {
		return errors.New("expected replacement digest in same kernel repository")
	}
	vals := maps.Clone(prev.Config)
	if vals == nil {
		vals = map[string]interface{}{}
	}
	kernel, _ := vals["kernel"].(map[string]interface{})
	kernel = maps.Clone(kernel)
	if kernel == nil {
		kernel = map[string]interface{}{}
	}
	kernel["image"] = next
	vals["kernel"] = kernel
	desired, err := renderManifest(ch, ns, vals)
	if err != nil {
		return err
	}
	if strings.Count(prev.Manifest, old) != 1 || desired != strings.Replace(prev.Manifest, old, next, 1) {
		return errors.New("repair would change resources beyond the kernel image")
	}
	found := false
	for _, doc := range releaseutil.SplitManifests(desired) {
		var meta metav1.PartialObjectMetadata
		if yaml.Unmarshal([]byte(doc), &meta) != nil || meta.Namespace != ns || meta.Kind == "TenantNamespace" {
			return errors.New("repair includes a resource outside fleet ownership")
		}
		if meta.Kind != "StatefulSet" || meta.Name != "kernel" {
			continue
		}
		var sts appsv1.StatefulSet
		if found || yaml.Unmarshal([]byte(doc), &sts) != nil || sts.Spec.Replicas == nil || *sts.Spec.Replicas != 1 {
			return errors.New("expected one kernel")
		}
		pod := sts.Spec.Template.Spec
		marker := false
		for _, v := range pod.Volumes {
			if v.Name == "installation" && v.ConfigMap != nil && v.ConfigMap.Name == "kernel-installation" &&
				(v.ConfigMap.Optional == nil || !*v.ConfigMap.Optional) {
				marker = true
			}
		}
		if !marker {
			return errors.New("missing required installation marker")
		}
		for _, c := range pod.Containers {
			if c.Name == "kernel" && c.Image == next {
				for _, m := range c.VolumeMounts {
					if m.Name == "installation" && m.MountPath == "/etc/tacplus/installation" && m.ReadOnly && m.SubPath == "" && m.SubPathExpr == "" {
						found = true
					}
				}
			}
		}
	}
	if !found || verifyBinding == nil {
		return errors.New("missing kernel or installation verifier")
	}
	if err := verifyBinding(); err != nil {
		return err
	}
	latest, err := cfg.Releases.Last(releaseName)
	if err != nil {
		return err
	}
	if latest.Version != observed {
		return errors.New("release changed during identity verification")
	}
	matches := func(rel *release.Release) bool {
		return rel.Namespace == ns && rel.Info != nil && rel.Manifest == desired &&
			len(rel.Hooks) == 0 && reflect.DeepEqual(rel.Chart, ch) && reflect.DeepEqual(rel.Config, vals)
	}
	if !resume {
		if latest.Info == nil || latest.Info.Status != release.StatusDeployed || latest.Manifest != prev.Manifest {
			return errors.New("release changed during identity verification")
		}
		if err := r.helmUpgrade(cfg, ch, vals); err != nil {
			return err
		}
	} else {
		for n := version + 1; n <= observed; n++ {
			attempt, err := cfg.Releases.Get(releaseName, n)
			if err != nil || !matches(attempt) {
				return errors.New("unexpected intervening release")
			}
			status := attempt.Info.Status
			if n == observed && status == release.StatusDeployed {
				return r.replaceFailedKernel(ctx, ns, old, next)
			}
			// Failed Helm rollback supersedes its source before recording failure.
			if n < observed && status == release.StatusSuperseded {
				continue
			}
			stale, _ := isStalePendingRelease(attempt, time.Now())
			if status != release.StatusFailed && !(stale && (status == release.StatusPendingUpgrade || status == release.StatusPendingRollback)) {
				return errors.New("not a failed or abandoned repair")
			}
		}
		// Replay the interrupted correction itself. Rolling back to the last
		// successful release would reinstall the broken Kernel.
		replay := action.NewRollback(cfg)
		replay.Version = observed
		replay.DisableHooks = true
		if err := replay.Run(releaseName); err != nil {
			return err
		}
	}
	latest, err = cfg.Releases.Last(releaseName)
	if err != nil || latest.Version != observed+1 || !matches(latest) || latest.Info.Status != release.StatusDeployed {
		return errors.New("unexpected kernel repair revision")
	}
	return r.replaceFailedKernel(ctx, ns, old, next)
}

// OrderedReady can strand an unready pod after an image correction. Retry
// the same repair with the original release revision until observed. This
// handles pod replacement only; the caller must still verify readiness.
func (r *Reconciler) replaceFailedKernel(ctx context.Context, ns, old, next string) error {
	reader := r.apiReader
	if reader == nil {
		reader = r.client
	}
	var st appsv1.StatefulSet
	if err := reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: "kernel"}, &st); err != nil {
		return err
	}
	if st.UID == "" || st.Spec.Replicas == nil || *st.Spec.Replicas != 1 || st.DeletionTimestamp != nil || st.Annotations[helmReleaseNameAnnotation] != releaseName ||
		st.Annotations[helmReleaseNamespaceAnnotation] != ns || st.Generation == 0 || st.Status.ObservedGeneration != st.Generation ||
		st.Status.UpdateRevision == "" || !kernelImage(st.Spec.Template.Spec, next) {
		return errors.New("corrected kernel revision not yet observed")
	}
	var p corev1.Pod
	if err := reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: "kernel-0"}, &p); err != nil {
		return err
	}
	rev := p.Labels[appsv1.ControllerRevisionHashLabelKey]
	if !metav1.IsControlledBy(&p, &st) || rev == "" || p.UID == "" || p.ResourceVersion == "" {
		return errors.New("unexpected kernel pod identity")
	}
	if rev == st.Status.UpdateRevision || p.DeletionTimestamp != nil || podReady(&p) || !podStuck(&p) {
		return nil
	}
	if !kernelImage(p.Spec, old) {
		return errors.New("unexpected kernel pod image")
	}
	return r.client.Delete(ctx, &p, client.Preconditions{UID: &p.UID, ResourceVersion: &p.ResourceVersion})
}

func kernelImage(spec corev1.PodSpec, image string) bool {
	for _, c := range spec.Containers {
		if c.Name == "kernel" {
			return c.Image == image
		}
	}
	return false
}

func isPinnedKernel(n reference.Named) bool {
	d, ok := n.(reference.Canonical)
	_, tagged := n.(reference.Tagged)
	return !tagged && ok && d.Digest().Algorithm() == "sha256" && strings.HasSuffix(n.Name(), "/kernel")
}
