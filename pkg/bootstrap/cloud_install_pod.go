// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/tacplus-dev/operator/pkg/helm"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
)

func installPod(ns, phase, image, secret string) *corev1.Pod {
	arch := helm.ArchToleration()
	write := phase == "initialize" || phase == "replacement-create"
	c := corev1.Container{Name: "offline", Image: image, Command: []string{"java", "-version"},
		SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
		VolumeMounts:    []corev1.VolumeMount{{Name: "data", MountPath: helm.KernelDataMount, ReadOnly: !write}}}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{GenerateName: "kernel-" + phase + "-", Namespace: ns},
		Spec: corev1.PodSpec{AutomountServiceAccountToken: ptr.To(false), RestartPolicy: corev1.RestartPolicyNever,
			ActiveDeadlineSeconds: ptr.To(int64(180)),
			Tolerations:           []corev1.Toleration{{Key: arch.Key, Operator: corev1.TolerationOperator(arch.Operator), Value: arch.Value, Effect: corev1.TaintEffect(arch.Effect)}},
			SecurityContext:       &corev1.PodSecurityContext{RunAsUser: ptr.To(int64(65532)), RunAsNonRoot: ptr.To(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Volumes:               []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-kernel-0", ReadOnly: !write}}}}}}
	if phase == "bind" {
		// Scheduling references the claim. Do not mount an unformatted disk.
		c.VolumeMounts = nil
	} else if phase == "replacement-create" || phase == "replacement-verify" {
		p.Spec.SecurityContext.RunAsGroup = ptr.To(int64(65532))
		c.SecurityContext.ReadOnlyRootFilesystem = ptr.To(true)
		c.TerminationMessagePath = "/dev/termination-log"
		mode := "verify"
		if write {
			mode = "create"
			p.Spec.SecurityContext.FSGroup = ptr.To(int64(65532))
		}
		c.Command = []string{"/schematic-operator", "replacement-directory", mode}
	} else {
		main := "com.github.tacplusdev.kernel.cluster.VerifyInstallation"
		if write {
			main = "com.github.tacplusdev.kernel.Main"
			p.Spec.SecurityContext.FSGroup = ptr.To(int64(65532))
		}
		c.Command = []string{"java", "-cp", "/app/kernel.jar", main, "--config", "/etc/tacplus/bootstrap.yaml"}
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "input", MountPath: "/etc/tacplus", ReadOnly: true})
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "input", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret, Items: []corev1.KeyToPath{
			{Key: "bootstrap.yaml", Path: "bootstrap.yaml"}, {Key: "marker.json", Path: "installation/marker.json"},
		}}}})
	}
	p.Spec.Containers = []corev1.Container{c}
	return p
}

func offlineBootstrap(doc []byte) ([]byte, error) {
	uc, err := ParseUniConfig(doc)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "kernel-offline-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	dir := filepath.Join(tmp, "config")
	if err := ExpandUniConfig(uc, dir); err != nil {
		return nil, err
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		return nil, err
	}
	if err := EnsureServiceDelegates(dir, cfg); err != nil {
		return nil, err
	}
	dc, err := BuildDeployConfigs(dir)
	if err != nil || len(dc.BootstrapYAMLs) != 1 {
		return nil, errors.New("expected one kernel bootstrap")
	}
	return dc.BootstrapYAMLs[0], nil
}

func (a *cloudInstall) configureBinder(source []byte) (string, error) {
	uc, err := ParseUniConfig(source)
	if err != nil {
		return "", errors.New("invalid installation document")
	}
	cfg, err := UniConfigOperator(uc)
	if err != nil {
		return "", errors.New("invalid operator configuration")
	}
	g, err := newGenerator()
	if err != nil {
		return "", err
	}
	image := g.KernelImage(cfg)
	if !pinnedImage.MatchString(image) {
		return "", errors.New("expected pinned kernel image")
	}
	a.bind = func(ctx context.Context, r kernelReceipt) error {
		_, err := a.runPod(ctx, r, image, "bind", "")
		return err
	}
	return image, nil
}

// run is intentionally not registered on the public command. The protected
// supervisor must continuously fence unrelated writers, controllers and traffic.
func (a cloudInstall) run(ctx context.Context, source []byte) ([]byte, string, error) {
	if _, ok := ctx.Deadline(); !ok {
		return nil, "", errors.New("expected bounded protected job")
	}
	image, err := a.configureBinder(source)
	if err != nil {
		return nil, "", err
	}
	var bootstrap []byte
	step := func(ctx context.Context, r kernelReceipt, phase string, doc []byte) (out []byte, err error) {
		if bootstrap == nil {
			bootstrap, err = offlineBootstrap(doc)
			if err != nil {
				return nil, errors.New("unable to render offline kernel configuration")
			}
		}
		// Project the exact initializing marker into the same immutable Secret.
		// Main must never observe a live phase change and fall through to serving.
		raw, err := markerDocument(r.installation, r.volumeUID, "initializing")
		if err != nil {
			return nil, err
		}
		c := a.client.CoreV1()
		m, err := c.ConfigMaps(r.namespace).Get(ctx, "kernel-installation", metav1.GetOptions{})
		if err != nil || !validMarkerObject(m, r.namespace) || string(m.UID) != r.markerUID || m.Data["marker.json"] != raw {
			return nil, errors.New("expected original initializing marker")
		}
		if err := a.check(ctx); err != nil {
			return nil, err
		}
		secrets := c.Secrets(r.namespace)
		// Scope the transient name to the sealed receipt. Never adopt an
		// existing input or continue installation after an uncertain Create.
		name := "kernel-offline-" + phase + "-" + r.receiptUID
		if _, err := secrets.Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			return nil, errors.New("offline input absence unconfirmed")
		}
		matches := func(s *corev1.Secret) bool {
			return s != nil && s.Namespace == r.namespace && s.Name == name && s.UID != "" && s.DeletionTimestamp == nil &&
				len(s.OwnerReferences) == 0 && ptr.Deref(s.Immutable, false) && len(s.Data) == 2 &&
				bytes.Equal(s.Data["bootstrap.yaml"], bootstrap) && string(s.Data["marker.json"]) == raw
		}
		s, err := secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: r.namespace},
			Immutable: ptr.To(true), Data: map[string][]byte{"bootstrap.yaml": bytes.Clone(bootstrap), "marker.json": []byte(raw)}}, metav1.CreateOptions{})
		if err != nil || !matches(s) {
			// Cleanup only. A conflicting object or lost fence must be reconciled
			// by the supervisor, never deleted on name alone.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if !apierrors.IsAlreadyExists(err) && a.check(cleanup) == nil {
				if actual, e := secrets.Get(cleanup, name, metav1.GetOptions{}); e == nil && matches(actual) && a.fence(cleanup) == nil {
					if e := secrets.Delete(cleanup, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &actual.UID}}); e == nil {
						return nil, errors.New("offline input Create unconfirmed, matching input removed")
					}
				}
			}
			return nil, errors.New("offline input requires owner reconciliation")
		}
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if e := secrets.Delete(cleanupCtx, s.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &s.UID}}); e != nil {
				err = errors.New("offline input cleanup unconfirmed")
			}
		}()
		if _, err := a.detached(ctx, r); err != nil {
			return nil, err
		}
		return a.runPod(ctx, r, image, phase, s.Name)
	}
	a.initialize = func(ctx context.Context, r kernelReceipt, b []byte) error {
		_, err := step(ctx, r, "initialize", b)
		return err
	}
	a.verify = func(ctx context.Context, r kernelReceipt, b []byte) ([]byte, error) { return step(ctx, r, "verify", b) }
	return a.start(ctx, source)
}

func (a cloudInstall) runPod(ctx context.Context, r kernelReceipt, image, phase, secret string) ([]byte, error) {
	return a.runOfflinePod(ctx, r, phase, installPod(r.namespace, phase, image, secret))
}

func (a cloudInstall) runOfflinePod(ctx context.Context, r kernelReceipt, phase string, pod *corev1.Pod) (out []byte, err error) {
	pods := a.client.CoreV1().Pods(r.namespace)
	if err := a.check(ctx); err != nil {
		return nil, err
	}
	p, err := pods.Create(ctx, pod, metav1.CreateOptions{})
	if err != nil || p.Name == "" || p.UID == "" {
		return nil, errors.New("offline pod creation unconfirmed")
	}
	cleanup := func() error {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return pods.Delete(cleanupCtx, p.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &p.UID}})
	}
	defer func() {
		if err != nil && cleanup != nil {
			_ = cleanup()
		}
	}()
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		if err := a.fence(ctx); err != nil {
			return false, err
		}
		cur, e := pods.Get(ctx, p.Name, metav1.GetOptions{})
		if e != nil || cur.UID != p.UID || cur.DeletionTimestamp != nil {
			return false, errors.New("lost offline pod identity")
		}
		switch cur.Status.Phase {
		case corev1.PodPending, corev1.PodRunning:
			return false, nil
		case corev1.PodSucceeded:
			if len(cur.Status.ContainerStatuses) == 1 {
				s := cur.Status.ContainerStatuses[0]
				if s.Name == "offline" && s.RestartCount == 0 && s.State.Terminated != nil && s.State.Terminated.ExitCode == 0 {
					if phase == "replacement-create" && s.State.Terminated.Message != "replacement-directory create" ||
						phase == "replacement-verify" && s.State.Terminated.Message != "replacement-directory verify" {
						return false, errors.New("unconfirmed replacement directory result")
					}
					return true, nil
				}
			}
		}
		return false, errors.New("offline kernel operation failed")
	})
	if err != nil {
		return nil, err
	}
	// The standard log endpoint combines stdout and stderr. Any extra
	// diagnostics must fail strict decoding, never be filtered into a pass.
	if phase == "verify" {
		const limit = 64 << 10
		stream, e := pods.GetLogs(p.Name, &corev1.PodLogOptions{Container: "offline", LimitBytes: ptr.To(int64(limit))}).Stream(ctx)
		if e != nil {
			return nil, errors.New("offline verification output unavailable")
		}
		out, err = io.ReadAll(io.LimitReader(stream, limit))
		if stream.Close() != nil || len(out) >= limit {
			return nil, errors.New("incomplete offline verification output")
		}
		if err != nil {
			return nil, errors.New("offline verification output unavailable")
		}
	}
	if err := cleanup(); err != nil {
		return nil, err
	}
	cleanup = nil // A later detach failure must not issue a second delete.
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		if err := a.fence(ctx); err != nil {
			return false, err
		}
		current, e := pods.Get(ctx, p.Name, metav1.GetOptions{})
		if e == nil && current.UID == p.UID {
			return false, nil
		}
		if !apierrors.IsNotFound(e) {
			return false, errors.New("offline pod removal unconfirmed")
		}
		pv, err := kernelVolume(ctx, a.client.CoreV1(), r.namespace, r.installation, r.claimUID)
		if phase == "bind" && errors.Is(err, errAwaitKernelBinding) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if phase == "bind" {
			r.volumeUID, r.handle = string(pv.UID), pv.Spec.CSI.VolumeHandle
		}
		_, err = a.detached(ctx, r)
		if errors.Is(err, errAttached) {
			return false, nil
		}
		return err == nil, err
	})
	return out, err
}
