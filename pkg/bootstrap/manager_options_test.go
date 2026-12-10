// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestManagerReadsSecretsDirectly(t *testing.T) {
	opts := managerOptions(runtime.NewScheme(), "operator", "fleet")
	if opts.Client.Cache == nil {
		t.Fatal("manager has no client cache options")
	}
	for _, obj := range opts.Client.Cache.DisableFor {
		if _, ok := obj.(*corev1.Secret); ok {
			return
		}
	}
	t.Error("Secrets are missing from the manager client's DisableFor list")
}
