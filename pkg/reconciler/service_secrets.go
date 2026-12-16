// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"bytes"
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tacplus-dev/operator/pkg/helm"
)

// SyncServiceSecrets updates only the keys the service reads. Use the API
// directly (no Secret informer) and keep admission errors out of diagnostics.
// An existing object is updated with its resourceVersion to detect conflicts.
func SyncServiceSecrets(ctx context.Context, reader client.Reader, writer client.Writer, ns string, inputs helm.ServiceSecrets, createNamespace bool) error {
	// Helm normally creates the legacy namespace at install time. The
	// service Secrets must exist before then. Never create a deployment's
	// pipeline-owned namespace or one for an empty input set.
	if createNamespace && len(inputs) > 0 {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		if err := writer.Create(ctx, namespace); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating namespace %s failed: %s", ns, secretErrorReason(err))
		}
	}
	for name, data := range inputs {
		var sec corev1.Secret
		err := reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &sec)
		switch {
		case apierrors.IsNotFound(err):
			sec.ObjectMeta = metav1.ObjectMeta{Namespace: ns, Name: name}
			sec.Data = data
			if err := writer.Create(ctx, &sec); err != nil {
				return fmt.Errorf("creating service Secret %s/%s failed: %s", ns, name, secretErrorReason(err))
			}
		case err != nil:
			return fmt.Errorf("reading service Secret %s/%s failed: %s", ns, name, secretErrorReason(err))
		default:
			if sec.Data == nil {
				sec.Data = make(map[string][]byte)
			}
			changed := false
			for key, value := range data {
				if prior, ok := sec.Data[key]; !ok || !bytes.Equal(prior, value) {
					sec.Data[key] = value
					changed = true
				}
			}
			if changed {
				if err := writer.Update(ctx, &sec); err != nil {
					return fmt.Errorf("updating service Secret %s/%s failed: %s", ns, name, secretErrorReason(err))
				}
			}
		}
	}
	return nil
}

// Keep transport and admission details out of the operator log.
func secretErrorReason(err error) string {
	if reason := apierrors.ReasonForError(err); reason != metav1.StatusReasonUnknown {
		return string(reason)
	}
	return "Unknown"
}
