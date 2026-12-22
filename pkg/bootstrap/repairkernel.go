// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"net/http"
	"time"

	"go.uber.org/zap"
	"helm.sh/helm/v3/pkg/action"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tacplus-dev/operator/pkg/deployment"
	"github.com/tacplus-dev/operator/pkg/reconciler"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// KernelRepair is one reviewed correction: the Helm revision that runs the
// failed image, that image, and the approved digest in the same repository.
type KernelRepair struct {
	Namespace         string
	Revision          int
	Current, Approved string
}

// RepairFreshKernel corrects only the Kernel image of a fresh installation,
// before or after the in-cluster operator took it over. It never contacts
// Kernel. Only the protected pipeline job's cmd/fresh-install reaches it: that
// job serializes writers of the release, and verify confirms the installation
// and its volume independently, just before the release is changed.
func RepairFreshKernel(ctx context.Context, config *rest.Config, repair KernelRepair, verify func(context.Context) error) error {
	if _, ok := ctx.Deadline(); !ok || config == nil || repair.Namespace == "" || repair.Revision < 1 || verify == nil {
		return errors.New("missing protected repair authority")
	}
	// Helm uses background requests. End them with the job.
	config = rest.CopyConfig(config)
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return &fleetTransport{ctx: ctx, fence: context.Context.Err, next: next}
	})
	kube, err := client.New(config, client.Options{})
	if err != nil {
		return errors.New("invalid repair client")
	}
	cfg := new(action.Configuration)
	if err := cfg.Init(&cliGetter{cfg: config, namespace: repair.Namespace}, repair.Namespace, "secret", func(string, ...interface{}) {}); err != nil {
		return errors.New("invalid repair client")
	}
	return repairFreshKernel(ctx, cfg, kube, repair, verify)
}

// How often a repair looks again for kernel-0's corrected revision, and for an
// interrupted attempt to become stale, which takes minutes. Tests shorten them.
var repairPoll, repairPendingPoll = 2 * time.Second, 30 * time.Second

func repairFreshKernel(ctx context.Context, cfg *action.Configuration, kube client.Client, repair KernelRepair, verify func(context.Context) error) error {
	var waiting error
	for {
		err := reconciler.RepairKernelImage(ctx, cfg, kube, zap.NewNop(), repair.Namespace, repair.Revision, repair.Current, repair.Approved, func() error {
			if err := verify(ctx); err != nil {
				return err
			}
			if err := repairSticks(ctx, kube, repair.Namespace, repair.Approved); err != nil {
				return err
			}
			return ctx.Err()
		})
		var pause time.Duration
		switch {
		case errors.Is(err, reconciler.ErrKernelNotObserved):
			pause = repairPoll
		case errors.Is(err, reconciler.ErrRepairPending):
			pause = repairPendingPoll
		default:
			if err != nil && ctx.Err() != nil {
				return errors.Join(waiting, err) // what the job ran out of time for
			}
			return err
		}
		waiting = err
		select {
		case <-ctx.Done():
			return errors.Join(waiting, ctx.Err())
		case <-time.After(pause):
		}
	}
}

// repairSticks refuses a repair that the in-cluster operator would undo. A
// running operator renders the document it started from, which may not be the
// one in the Secret, and puts that image back once Kernel answers it, so it
// must be stopped. The document it starts from next must name the approved
// image, and its deployment this namespace: that is where such an operator runs.
// Errors never quote the document.
func repairSticks(ctx context.Context, kube client.Client, ns, image string) error {
	var dep appsv1.Deployment
	err := kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: "schematic-operator"}, &dep)
	if err != nil && !apierrors.IsNotFound(err) {
		return errors.New("cannot read the in-cluster operator's Deployment")
	}
	var pods corev1.PodList
	if err := kube.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app": "schematic-operator"}); err != nil {
		return errors.New("cannot list the in-cluster operator's pods")
	}
	if (err == nil && ptr.Deref(dep.Spec.Replicas, 1) != 0) || len(pods.Items) != 0 {
		return errors.New("the in-cluster operator is running: scale it to zero before the repair")
	}
	var secret corev1.Secret
	if err := kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: UniConfigSecretName}, &secret); err != nil {
		return errors.New("cannot read the uni-config Secret")
	}
	uc, err := ParseUniConfig(secret.Data[UniConfigSecretKey])
	if err != nil {
		return errors.New("the uni-config Secret does not hold a valid document")
	}
	op, err := protoOperator.ConfigFromBytes([]byte(uc.GetOperator()))
	if err != nil {
		return errors.New("the uni-config Secret does not hold a valid document")
	}
	g, err := newGenerator()
	if err != nil {
		return err
	}
	if deployment.Namespace(op.GetDeployment()) != ns || g.KernelImage(op) != image {
		return errors.New("the uni-config Secret does not pin the approved kernel image for this namespace: pin it before the repair")
	}
	return nil
}
