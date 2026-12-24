// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"encoding/base64"
	"math/rand/v2"
	"testing"

	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestFreshFleetHandoffSecretSizes(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	r := fixtureReceipt()
	r.namespace = "tac-prod"
	doc := takeoverDocument(t, r, withTenantServices)
	var staged freshRelease
	if err := stageUniConfig(doc, true, &r, &staged); err != nil {
		t.Fatal("could not stage fresh fleet")
	}

	files := make([]*loader.BufferedFile, 0, len(staged.charts.Files))
	for name, data := range staged.charts.Files {
		files = append(files, &loader.BufferedFile{Name: name, Data: data})
	}
	ch, err := loader.LoadFiles(files)
	if err != nil {
		t.Fatal("could not load fresh fleet chart")
	}
	install := action.NewInstall(new(action.Configuration))
	install.ClientOnly, install.DryRun, install.SkipCRDs = true, true, true
	install.ReleaseName, install.Namespace = "schematic", r.namespace
	rel, err := install.Run(ch, staged.values)
	if err != nil || rel.Manifest == "" || rel.Chart == nil {
		t.Fatal("could not render complete fresh fleet release")
	}

	// Kernel stores the serialized bootstrap YAML, including tenant workloads.
	kernel, _ := rel.Config["kernel0"].(map[string]any)
	config, _ := kernel["config"].(string)
	if len(config) == 0 || len(config) > corev1.MaxSecretSize {
		t.Errorf("Kernel config size %d bytes, want 1 to %d", len(config), corev1.MaxSecretSize)
	}

	// Let Helm compress and base64-encode the manifest, config and chart
	// together. Kubernetes counts the bytes in Secret.Data.
	secrets := fake.NewClientset().CoreV1().Secrets(r.namespace)
	if err := driver.NewSecrets(secrets).Create("release", rel); err != nil {
		t.Fatal("could not encode fresh fleet release")
	}
	secret, err := secrets.Get(t.Context(), "release", metav1.GetOptions{})
	if err != nil {
		t.Fatal("could not read encoded fresh fleet release")
	}
	encoded, err := encodedReleaseSize(rel)
	if err != nil || encoded != len(secret.Data["release"]) {
		t.Fatal("release budget diverges from Helm storage driver")
	}
	if size := len(secret.Data["release"]); size == 0 || size > corev1.MaxSecretSize {
		t.Errorf("encoded Helm release size %d bytes, want 1 to %d", size, corev1.MaxSecretSize)
	}
	// A large, poorly compressible chart can overflow even if the bootstrap fits.
	rng := rand.New(rand.NewPCG(123, 456))
	data := make([]byte, corev1.MaxSecretSize)
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	rel.Config["padding"] = base64.StdEncoding.EncodeToString(data)
	if err := checkReleaseSize(rel); err == nil {
		t.Fatal("accepted oversized Helm release")
	}
}
