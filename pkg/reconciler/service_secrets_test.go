// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/tacplus-dev/operator/pkg/helm"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestServiceSecretsRotateOnlyConsumer(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	const namespace = "fixture"
	inputs := helm.ServiceSecrets{
		"oauth-pipeline-secrets":   {"apple_signin_key_p8": []byte("synthetic-first")},
		"mailbox-pipeline-secrets": {"gmail_service_account_json": []byte("synthetic-mail")},
	}
	read := func(name, key, want string) string {
		t.Helper()
		var sec corev1.Secret
		if err := c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: name + "-pipeline-secrets"}, &sec); err != nil {
			t.Fatal(err)
		}
		value, ok := sec.Data[key]
		if !ok || string(value) != want || len(sec.Data) != 1 {
			t.Fatalf("wrong data for %s", name)
		}
		return sec.ResourceVersion
	}
	apply := func() {
		t.Helper()
		if err := SyncServiceSecrets(t.Context(), c, c, namespace, inputs, false); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	first := read("oauth", "apple_signin_key_p8", "synthetic-first")
	mail := read("mailbox", "gmail_service_account_json", "synthetic-mail")
	apply()
	if read("oauth", "apple_signin_key_p8", "synthetic-first") != first {
		t.Error("unchanged credential rewritten")
	}
	inputs["oauth-pipeline-secrets"]["apple_signin_key_p8"] = []byte("synthetic-next")
	apply()
	if read("oauth", "apple_signin_key_p8", "synthetic-next") == first {
		t.Error("failed to rotate")
	}
	inputs["oauth-pipeline-secrets"]["apple_signin_key_p8"] = []byte{}
	apply()
	read("oauth", "apple_signin_key_p8", "")
	if read("mailbox", "gmail_service_account_json", "synthetic-mail") != mail {
		t.Error("unrelated service rewritten")
	}
}

func TestServiceSecretsRefuseWithoutLeakingDiagnostics(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
		return fmt.Errorf("synthetic-diagnostic")
	}}).Build()
	err := SyncServiceSecrets(t.Context(), c, c, "fixture", helm.ServiceSecrets{"oauth-pipeline-secrets": {"apple_signin_key_p8": []byte("synthetic-key")}}, false)
	if err == nil || !strings.HasSuffix(err.Error(), "Unknown") || strings.Contains(err.Error(), "synthetic") {
		t.Error("failed write not refused safely")
	}
}

func TestServiceSecretsPrepareInstallNamespace(t *testing.T) {
	const ns = "fixture"
	inputs := helm.ServiceSecrets{"oauth-pipeline-secrets": {"apple_signin_key_p8": []byte("synthetic")}}
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				if err := cl.Get(ctx, client.ObjectKey{Name: obj.GetNamespace()}, &corev1.Namespace{}); err != nil {
					return err
				}
			}
			return cl.Create(ctx, obj, opts...)
		},
	}).Build()
	if err := SyncServiceSecrets(t.Context(), c, c, ns, inputs, false); err == nil || !strings.Contains(err.Error(), "NotFound") {
		t.Fatal("deployment install created a pipeline-owned namespace")
	}
	for range 2 {
		if err := SyncServiceSecrets(t.Context(), c, c, ns, inputs, true); err != nil {
			t.Fatalf("legacy first install or retry: %v", err)
		}
	}
}
