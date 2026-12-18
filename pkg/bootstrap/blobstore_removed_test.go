package bootstrap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/tacplus-dev/operator/pkg/helm"
)

// The current blobstore does not ship in 3.0 (tacplus-dev/operator#105): it is
// being redesigned, and its operator fields are reserved. There is no
// compatibility window, so an operator.yaml written before the cutover that
// still asks for it gets nothing of it: no workload, Service, port, config or
// kernel identity. The uni-config, which refuses unknown fields, names them
// retired. The legacy operator.yaml path (LoadConfig) drops the reserved keys
// today; refusing them there would also do, so either is accepted below, but
// a load that succeeds must render nothing of blobstore.

// preCutoverBlobstore is every blobstore setting an operator.yaml could carry.
var preCutoverBlobstore = []struct{ parent, key string }{
	{"optional_services", "blobstore"},
	{"topology", "blobstore_nodes"},
	{"runtime_memory", "blobstore_limit_mib"},
}

func preCutoverBlobstoreValue(key string) any {
	switch key {
	case "blobstore":
		return true
	case "blobstore_nodes":
		return 2
	}
	return 400
}

func TestBlobstoreRendersNowhereEvenWhenOldSettingsAskForIt(t *testing.T) {
	dir := writeDeploymentFixture(t, deploymentFixtureConfig())
	path := filepath.Join(dir, OperatorSettingsFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := yaml.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	for _, f := range preCutoverBlobstore {
		child(settings, f.parent)[f.key] = preCutoverBlobstoreValue(f.key)
	}
	data, err = yaml.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	writeFileString(t, path, string(data))

	cfg, err := LoadConfig(dir)
	if err != nil {
		if !strings.Contains(err.Error(), "blobstore") {
			t.Fatalf("LoadConfig refused the old settings without naming blobstore: %v", err)
		}
		return
	}
	for _, name := range DeployedKernelAuthServices(cfg) {
		if name == "blobstore" {
			t.Errorf("blobstore is a deployed kernel-authenticated service: %v", DeployedKernelAuthServices(cfg))
		}
	}

	dc, err := BuildDeployConfigs(dir)
	if err != nil {
		t.Fatal(err)
	}
	for name := range ServiceConfigValues(dc) {
		if strings.HasPrefix(name, "blobstore") {
			t.Errorf("a blobstore bootstrap config is built: %s", name)
		}
	}

	charts, err := helm.New("test", "1.2", nil, nil, nil).Generate(cfg, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range charts.Files {
		if strings.Contains(path, "blobstore") {
			t.Errorf("blobstore rendered %s", path)
		}
		if strings.Contains(string(body), "blobstore") {
			t.Errorf("%s names blobstore:\n%s", path, body)
		}
		// blobstore's two in-cluster ports.
		for _, port := range []string{"name: bytes\n", "name: peer\n"} {
			if strings.Contains(string(body), port) {
				t.Errorf("%s publishes blobstore's port %q:\n%s", path, strings.TrimSpace(port), body)
			}
		}
	}
}

func TestParseUniConfigRefusesTheRetiredBlobstoreFields(t *testing.T) {
	for _, f := range preCutoverBlobstore {
		t.Run(f.key, func(t *testing.T) {
			_, err := ParseUniConfig(editUniConfig(t, func(d map[string]any) {
				child(d, "operator", f.parent)[f.key] = preCutoverBlobstoreValue(f.key)
			}))
			want := "operator." + f.parent + "." + f.key + " (retired)"
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("ParseUniConfig error = %v, want it to name %q", err, want)
			}
		})
	}
}
