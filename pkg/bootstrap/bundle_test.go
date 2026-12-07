package bootstrap

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

// TestBundleRoundTripPreservesServiceNames is #83: expand wrote a service
// billing-service to configs/billing-service.yaml, the very name it gave the
// service-local config of a service billing, and pack read it back as that
// config, so the round trip lost the service. Side by side, both survive.
func TestBundleRoundTripPreservesServiceNames(t *testing.T) {
	b := &Bundle{
		Config: "settings\n",
		Crypto: "pki\n",
		CACert: "ca\n",
		Services: map[string]string{
			"billing":         "billing bootstrap\n",
			"billing-service": "billing-service bootstrap\n",
		},
		ServiceConfigs: map[string]string{"billing": "billing service-local config\n"},
	}
	dir := filepath.Join(t.TempDir(), "expanded")
	if err := ExpandBundle(b, dir); err != nil {
		t.Fatalf("ExpandBundle: %v", err)
	}
	got, err := PackBundle(dir)
	if err != nil {
		t.Fatalf("PackBundle: %v", err)
	}
	if !maps.Equal(got.Services, b.Services) || !maps.Equal(got.ServiceConfigs, b.ServiceConfigs) {
		t.Fatalf("service lost: Services=%v ServiceConfigs=%v, want Services=%v ServiceConfigs=%v",
			got.Services, got.ServiceConfigs, b.Services, b.ServiceConfigs)
	}
}

// TestPackBundleReadsTheOldLayout: a directory expanded before #83 has no
// service-configs/ and keeps a service's service-local config in
// configs/<name>-service.yaml. It still packs as it always did.
func TestPackBundleReadsTheOldLayout(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{
		"operator.yaml":                "settings\n",
		"crypto.yaml":                  "pki\n",
		"ca.pem":                       "ca\n",
		"configs/billing.yaml":         "billing bootstrap\n",
		"configs/billing-service.yaml": "billing service-local config\n",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := PackBundle(dir)
	if err != nil {
		t.Fatalf("PackBundle: %v", err)
	}
	if want := map[string]string{"billing": "billing bootstrap\n"}; !maps.Equal(got.Services, want) {
		t.Errorf("Services = %v, want %v", got.Services, want)
	}
	if want := map[string]string{"billing": "billing service-local config\n"}; !maps.Equal(got.ServiceConfigs, want) {
		t.Errorf("ServiceConfigs = %v, want %v", got.ServiceConfigs, want)
	}
}
