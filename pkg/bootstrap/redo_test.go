package bootstrap

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// No tenant's Stratum is admitted to call redo any more:
// Stratum journals to its members' own claims and declares no S2S client of
// redolog.Redo (stratum#87), so the embedded registry gives its delegate no
// redo. Nothing renders redo for Stratum.
func TestNoStandaloneRedoDelegateOrGrant(t *testing.T) {
	dir := t.TempDir()
	kernelPath := setupKernelYAML(t, dir, nil)
	cfg := tenantTestConfig()
	cfg.Namespace = ""
	cfg.Deployment = "prod"
	cfg.TenantIds = map[string]string{"acme": "a1b2c3d4", "beta": "b1c2d3e4"}

	if err := EnsureServiceDelegates(dir, cfg); err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	for _, d := range loadDelegates(t, kernelPath) {
		if d.Name == "redo" {
			t.Error("unexpected standalone redo delegate")
		}
		if d.Name == stratumServiceName {
			seen[d.TenantNamespace] = true
		}
		for _, as := range d.AuthorizedServices {
			if as == "redo" {
				t.Errorf("unexpected redo grant to %s", d.Name)
			}
		}
	}
	for _, ns := range []string{"/tenants/acme", "/tenants/beta"} {
		if !seen[ns] {
			t.Errorf("no stratum delegate for %s: %v", ns, seen)
		}
	}
}

func TestNoStandaloneRedoConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := stratumTestConfig(t)
	if err := SaveSettings(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := SaveCrypto(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "services", "kernel.yaml"), []byte("{}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(dc.BootstrapYAMLs[0], []byte("redo_config")) {
		t.Error("kernel holder still includes redo_config")
	}
	if _, ok := ServiceConfigValues(dc)["redo0"]; ok {
		t.Error("chart values still include redo0")
	}
}

// As with Blobstore, the legacy loader may drop reserved fields. In that
// case they must not activate a standalone service.
func TestNoStandaloneRedoFromLegacySettings(t *testing.T) {
	dir := t.TempDir()
	writeFileString(t, filepath.Join(dir, OperatorSettingsFile), "fqdn: cluster.example.com\nredo_storage_class: regional-pd\nruntime_memory: {redo_limit_mib: 320}\n")
	cfg, err := LoadConfig(dir)
	if err != nil {
		if !strings.Contains(err.Error(), "redo") {
			t.Fatal(err)
		}
		return
	}
	for _, name := range DeployedKernelAuthServices(cfg) {
		if name == "redo" {
			t.Error("legacy settings enabled standalone redo")
		}
	}
}
