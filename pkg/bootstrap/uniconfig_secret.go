// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

type secretGetter func(ctx context.Context, namespace, name string) (*corev1.Secret, error)

func newSecretGetter(cfg *rest.Config) (secretGetter, error) {
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, namespace, name string) (*corev1.Secret, error) {
		return client.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
	}, nil
}

// A failed GET can carry server-supplied text. Preserve the cause for callers
// while exposing only the Secret's identity and the HTTP status in diagnostics.
type secretGetError struct {
	namespace string
	cause     error
}

func (e *secretGetError) Error() string {
	message := fmt.Sprintf("getting Secret %s/%s failed", e.namespace, UniConfigSecretName)
	var status apierrors.APIStatus
	if errors.As(e.cause, &status) {
		code := int(status.Status().Code)
		return fmt.Sprintf("%s: HTTP %d %s", message, code, http.StatusText(code))
	}
	return message
}

func (e *secretGetError) Unwrap() error { return e.cause }

func loadUniConfigSecret(ctx context.Context, get secretGetter, namespace string) ([]byte, bool, error) {
	secret, err := get(ctx, namespace, UniConfigSecretName)
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, &secretGetError{namespace: namespace, cause: err}
	}
	data := secret.Data[UniConfigSecretKey]
	if len(data) == 0 {
		return nil, false, fmt.Errorf("Secret %s/%s has no key %q", namespace, UniConfigSecretName, UniConfigSecretKey)
	}
	return data, true, nil
}

func legacyChartConfig(dir string) []string {
	var values []string
	// An unreadable mount cannot establish that a chart value is empty.
	for _, file := range []struct{ name, value string }{
		{OperatorSettingsFile, "config.settings"}, {OperatorCryptoFile, "config.crypto"},
	} {
		data, err := os.ReadFile(filepath.Join(dir, file.name))
		if len(bytes.TrimSpace(data)) != 0 || (err != nil && !os.IsNotExist(err)) {
			values = append(values, file.value)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, OperatorImagesFile)); !os.IsNotExist(err) {
		values = append(values, "config.images")
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return append(values, "config.bundle")
	}
	for _, entry := range entries {
		switch entry.Name() {
		case OperatorSettingsFile, OperatorCryptoFile, OperatorImagesFile:
		default:
			return append(values, "config.bundle")
		}
	}
	return values
}

// useUniConfigSecret selects the deployment's only source. When the Secret
// exists, config.* must be empty. There is no merge or field-by-field comparison.
// When the Secret is absent, config.* supplies the whole deployment.
func useUniConfigSecret(ctx context.Context, get secretGetter, namespace, legacyDir, expandDir string, log *zap.Logger) (string, []byte, error) {
	data, found, err := loadUniConfigSecret(ctx, get, namespace)
	if err != nil {
		return "", nil, err
	}
	if !found {
		return legacyDir, nil, nil
	}
	if values := legacyChartConfig(legacyDir); len(values) != 0 {
		return "", nil, fmt.Errorf("uni-config: both the Secret %s/%s and the chart's %s are set: the uni-config is the deployment's one source, so install the chart without config.* (or delete the Secret to run from config.*); nothing is merged", namespace, UniConfigSecretName, strings.Join(values, ", "))
	}
	if err := ValidateUniConfig(data); err != nil {
		return "", nil, err
	}
	uc, err := ParseUniConfig(data)
	if err != nil {
		return "", nil, err
	}
	digest, err := UniConfigDigest(uc)
	if err != nil {
		return "", nil, err
	}
	if err := ExpandUniConfig(uc, expandDir); err != nil {
		return "", nil, err
	}
	log.Info("running from the uni-config Secret", zap.String("namespace", namespace), zap.String("secret", UniConfigSecretName), zap.String("digest", digest))
	return expandDir, data, nil
}

// watchUniConfigSecret polls by name because the operator only needs GET.
func watchUniConfigSecret(ctx context.Context, get secretGetter, namespace string, loaded []byte, interval time.Duration) <-chan struct{} {
	changed := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pollCtx, cancel := context.WithTimeout(ctx, interval)
				secret, err := get(pollCtx, namespace, UniConfigSecretName)
				cancel()
				if apierrors.IsNotFound(err) || (err == nil && !bytes.Equal(secret.Data[UniConfigSecretKey], loaded)) {
					close(changed)
					return
				}
			}
		}
	}()
	return changed
}
