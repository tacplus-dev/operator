package bootstrap

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

// TestExpandBundleRefusesANameThatIsNotOnePathElement is #84: expand joined
// the bundle's keys into configs/<name>.yaml and service-configs/<name>.yaml
// unchecked, so a key ../../x wrote outside the expanded directory. A bad key,
// in either map, refuses the whole bundle by name before anything is written.
func TestExpandBundleRefusesANameThatIsNotOnePathElement(t *testing.T) {
	for _, tc := range []struct {
		name string
		b    *Bundle
		key  string
	}{
		{"services ../../x", &Bundle{Services: map[string]string{"echo": "ok\n", "../../x": "escaped\n"}}, "../../x"},
		{"services a/b", &Bundle{Services: map[string]string{"echo": "ok\n", "a/b": "nested\n"}}, "a/b"},
		{"service_configs ../../x", &Bundle{
			Services:       map[string]string{"echo": "ok\n"},
			ServiceConfigs: map[string]string{"../../x": "escaped\n"},
		}, "../../x"},
		{"service_configs a/b", &Bundle{
			Services:       map[string]string{"echo": "ok\n"},
			ServiceConfigs: map[string]string{"a/b": "nested\n"},
		}, "a/b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "one", "two", "expanded")
			err := ExpandBundle(tc.b, dir)
			if err == nil {
				t.Fatalf("ExpandBundle accepted key %q", tc.key)
			}
			if !strings.Contains(err.Error(), strconv.Quote(tc.key)) {
				t.Errorf("error %q does not name the key %q", err, tc.key)
			}
			var written []string
			if err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
				if path != root {
					written = append(written, path)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(written) > 0 {
				t.Errorf("refused bundle still wrote %v", written)
			}
		})
	}
}

func TestValidBundleName(t *testing.T) {
	for _, name := range []string{"echo", "bootstrap0", "eventbus1", "stratum-acme0", "coop-thescottsweb-com", "billing-service", "0abc"} {
		if err := validBundleName(name); err != nil {
			t.Errorf("validBundleName(%q) = %v, want nil", name, err)
		}
	}
	for _, name := range []string{"", ".", "..", "../x", "a/b", `a\b`, "a\x00b", ".hidden", "Echo", "a.b", "-a", "a-", strings.Repeat("a", 64)} {
		if err := validBundleName(name); err == nil {
			t.Errorf("validBundleName(%q) = nil, want an error", name)
		}
	}
}

// TestPackBundleRefusesABadFileName: pack reads names from file names, and a
// file whose stem expand would never have written is refused, in configs/ and
// in service-configs/.
func TestPackBundleRefusesABadFileName(t *testing.T) {
	for _, bad := range []string{"configs/Bad.Name.yaml", "service-configs/.hidden.yaml", `configs/a\b.yaml`} {
		t.Run(bad, func(t *testing.T) {
			dir := t.TempDir()
			for name, data := range map[string]string{
				"operator.yaml":                "settings\n",
				"crypto.yaml":                  "pki\n",
				"ca.pem":                       "ca\n",
				"configs/billing.yaml":         "billing bootstrap\n",
				"service-configs/billing.yaml": "billing service-local config\n",
				bad:                            "bad\n",
			} {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			stem := strings.TrimSuffix(filepath.Base(bad), ".yaml")
			_, err := PackBundle(dir)
			if err == nil || !strings.Contains(err.Error(), strconv.Quote(stem)) {
				t.Fatalf("PackBundle = %v, want an error naming %q", err, stem)
			}
		})
	}
}
