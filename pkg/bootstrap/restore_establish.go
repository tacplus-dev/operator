// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/utils/ptr"
)

// EstablishKernelRestore creates evidence only. The protected caller holds
// continuous exclusion and rechecks preparation, source and independent
// publication and mapping inputs in fence. Never adopt or retry a partial run.
func EstablishKernelRestore(ctx context.Context, client kubernetes.Interface, md metadata.Interface, source []byte,
	plan KernelRestore, stages map[string]RestoreStage, config, digest string,
	fence func(context.Context) error, retain func(context.Context, string, string) error) (KernelRestore, error) {
	a := plan.Target.install()
	var zero KernelRestore
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil || client == nil || md == nil || fence == nil || retain == nil || !a.validFreshTarget() ||
		plan.ReceiptUID != "" || plan.MarkerUID != "" || plan.MarkerVersion != "" || plan.SecretUID != "" || len(validation.IsDNS1123Subdomain(plan.Secret)) != 0 || plan.MaxBytes <= 0 || len(stages) != 4 {
		return zero, errors.New("invalid restore establishment request")
	}
	a.client, a.fence = client, fence
	r := a.target
	r.claimUID, r.volumeUID, r.handle = plan.ClaimUID, plan.VolumeUID, plan.Handle
	raw, err := (restoreBinding{r, plan.Manifest, plan.Targets}).markerDocument()
	if err != nil {
		return zero, err
	}
	if err := a.check(ctx); err != nil {
		return zero, err
	}
	if err := a.checkFresh(ctx); err != nil {
		return zero, err
	}
	api := client.CoreV1()
	secrets := api.Secrets(r.namespace)
	if _, err := secrets.Get(ctx, plan.Secret, meta.GetOptions{}); !apierrors.IsNotFound(err) {
		return zero, errors.New("restore input absence unconfirmed")
	}
	doc, boot, err := renderRestore(source, plan, config, digest)
	if err != nil {
		return zero, err
	}
	defer clear(doc)
	defer clear(boot)
	volume, err := a.detached(ctx, r)
	if err != nil {
		return zero, err
	}
	markers, receipts := api.ConfigMaps(r.namespace), api.ConfigMaps(a.owner)
	validMarker := func(m *core.ConfigMap) bool { return validMarkerObject(m, r.namespace) && m.Data["marker.json"] == raw }
	check := func() error {
		if err := a.checkRestoreDisks(ctx, md, r, plan, stages); err != nil {
			return err
		}
		if r.markerUID != "" {
			m, err := markers.Get(ctx, "kernel-installation", meta.GetOptions{})
			if err != nil || !validMarker(m) || string(m.UID) != r.markerUID || m.ResourceVersion != plan.MarkerVersion {
				return errors.New("restoring marker changed")
			}
		}
		if r.receiptUID != "" {
			cm, err := receipts.Get(ctx, cloudReceiptName, meta.GetOptions{})
			if err != nil || !a.validReceipt(cm, a.receipt(r, volume, doc)) || string(cm.UID) != r.receiptUID {
				return errors.New("restore receipt changed")
			}
		}
		return a.check(ctx)
	}
	if err := check(); err != nil {
		return zero, err
	}
	m, err := markers.Create(ctx, &core.ConfigMap{
		ObjectMeta: meta.ObjectMeta{Name: "kernel-installation", Namespace: r.namespace},
		Data:       map[string]string{"marker.json": raw},
	}, meta.CreateOptions{})
	if err != nil || !validMarker(m) {
		return zero, errors.New("unconfirmed restoring marker Create")
	}
	r.markerUID = string(m.UID)
	plan.MarkerUID, plan.MarkerVersion = r.markerUID, m.ResourceVersion
	if err := check(); err != nil {
		return zero, err
	}
	cm, err := receipts.Create(ctx, &core.ConfigMap{
		ObjectMeta: meta.ObjectMeta{Name: cloudReceiptName, Namespace: a.owner},
		Immutable:  ptr.To(true), Data: a.receipt(r, volume, doc),
	}, meta.CreateOptions{})
	if err != nil || !a.validReceipt(cm, a.receipt(r, volume, doc)) {
		return zero, errors.New("unconfirmed restore receipt Create")
	}
	r.receiptUID = string(cm.UID)
	plan.ReceiptUID = r.receiptUID
	if err := check(); err != nil {
		return zero, err
	}
	if err := retain(ctx, r.receiptUID, config); err != nil {
		return zero, err
	}
	if err := check(); err != nil {
		return zero, err
	}
	s, err := secrets.Create(ctx, &core.Secret{
		ObjectMeta: meta.ObjectMeta{Name: plan.Secret, Namespace: r.namespace},
		Type:       core.SecretTypeOpaque, Immutable: ptr.To(true),
		Data: map[string][]byte{"bootstrap.yaml": boot, "marker.json": []byte(raw)},
	}, meta.CreateOptions{})
	if err != nil || s.Type != core.SecretTypeOpaque || !validRestoreInput(s, plan, raw, digest) {
		return zero, errors.New("unconfirmed restore input Create")
	}
	plan.SecretUID = string(s.UID)
	if err := CheckKernelRestoreStorage(ctx, client, md, plan, stages, digest); err != nil {
		return zero, err
	}
	if err := check(); err != nil {
		return zero, err
	}
	return plan, nil
}

// CheckKernelRestoreSource reproduces both established digests and the image
// from the independently pinned preparation source without exposing its bytes.
func CheckKernelRestoreSource(source []byte, plan KernelRestore, config, digest string) error {
	doc, boot, err := renderRestore(source, plan, config, digest)
	clear(doc)
	clear(boot)
	return err
}

func renderRestore(source []byte, plan KernelRestore, config, digest string) ([]byte, []byte, error) {
	a := plan.Target.install()
	r := a.target
	r.claimUID, r.volumeUID, r.handle = plan.ClaimUID, plan.VolumeUID, plan.Handle
	u, k, err := a.unboundSource(source)
	if err != nil {
		return nil, nil, err
	}
	image, err := a.configureBinder(source)
	if err != nil || image != plan.Image {
		return nil, nil, errors.New("unexpected restore image")
	}
	doc, err := bindKernel(u, k, r)
	if err != nil || configDigest(doc) != config || validateUniConfigForInstallation(doc, true, &r) != nil {
		clear(doc)
		return nil, nil, errors.New("invalid bound restore configuration")
	}
	boot, err := offlineBootstrap(doc)
	if err != nil || len(boot) == 0 || configDigest(boot) != digest {
		clear(doc)
		clear(boot)
		return nil, nil, errors.New("unexpected restore bootstrap")
	}
	return doc, boot, nil
}
