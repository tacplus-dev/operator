// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"io"
	"strings"
	"testing"

	"github.com/tacplus-dev/operator/pkg/helm"
	"github.com/tacplus-dev/operator/pkg/reconciler"
	"helm.sh/helm/v3/pkg/action"
	helmchart "helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/storage"
	"helm.sh/helm/v3/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCLIApplyGuardsBeforeWrites(t *testing.T) {
	const ns = "fixture"
	chart := func(line string, managed bool) *helmchart.Chart {
		metadata := &helmchart.Metadata{Name: "schematic", Version: "0.1.0", APIVersion: helmchart.APIVersionV2, AppVersion: line}
		if managed {
			metadata.Annotations = map[string]string{"tacplus.dev/ownership": "fleet-v1"}
		}
		return &helmchart.Chart{Metadata: metadata}
	}
	for _, tc := range []struct {
		name, current, next          string
		existingOwner, incomingOwner bool
		refusal                      string
		overlay                      release.Status
	}{
		{"installed-owner", "3-0", "3-0", true, false, "owner-managed", ""},
		{"first-owner", "", "3-0", false, true, "legacy chart", ""},
		{"incoming-owner", "3-0", "3-0", false, true, "legacy chart", ""},
		{"cross-major", "2-9", "3-0", false, false, "rolling release line", ""},
		{"cross-minor", "3-0", "3-1", false, false, "rolling release line", ""},
		{"fresh", "", "3-0", false, false, "", ""},
		{"same-line", "3-0", "3-0", false, false, "", ""},
		{"failed-over-owner", "3-0", "3-0", true, false, "owner-managed", release.StatusFailed},
		{"failed-over-line", "2-9", "3-0", false, false, "rolling release line", release.StatusFailed},
		{"superseded-over-owner", "3-0", "3-0", true, false, "owner-managed", release.StatusSuperseded},
		{"failed-over-same-line", "3-0", "3-0", false, false, "", release.StatusFailed},
		{"failed-first-install", "", "3-0", false, false, "", release.StatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &action.Configuration{Releases: storage.Init(driver.NewMemory()), KubeClient: &kubefake.PrintingKubeClient{Out: io.Discard}, Log: func(string, ...interface{}) {}, Capabilities: chartutil.DefaultCapabilities}
			before := 0
			if tc.current != "" {
				if _, err := cliHelmInstall(cfg, chart(tc.current, tc.existingOwner), ns, false, nil); err != nil {
					t.Fatal(err)
				}
				before = 1
			}
			if tc.overlay != "" {
				before++
				failed := &release.Release{Name: "schematic", Namespace: ns, Version: before, Info: &release.Info{Status: tc.overlay}, Chart: chart(tc.next, false)}
				if err := cfg.Releases.Create(failed); err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			c := fake.NewClientBuilder().Build()
			calls := 0
			err := applyCLIRelease(cfg, chart(tc.next, tc.incomingOwner), ns, true, 0, nil, func(fresh bool) error {
				calls++
				if fresh != (before == 0) {
					t.Fatal("unexpected install mode")
				}
				return reconciler.SyncServiceSecrets(ctx, c, c, ns, helm.ServiceSecrets{"fixture-input": {"value": []byte("synthetic")}}, fresh)
			})
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) {
					t.Errorf("expected %s, got %v", tc.refusal, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			var secrets corev1.SecretList
			var namespaces corev1.NamespaceList
			if err := c.List(ctx, &secrets); err != nil {
				t.Fatal(err)
			}
			if err := c.List(ctx, &namespaces); err != nil {
				t.Fatal(err)
			}
			releases, err := cfg.Releases.ListReleases()
			if err != nil {
				t.Fatal(err)
			}
			writes, created := 0, 0
			if tc.refusal == "" {
				writes = 1
				if before == 0 {
					created = 1
				}
			}
			if calls != writes || len(secrets.Items) != writes || len(namespaces.Items) != created || len(releases) != before+writes {
				t.Fatalf("sync calls=%d, secrets=%d, namespaces=%d, release revisions=%d", calls, len(secrets.Items), len(namespaces.Items), len(releases))
			}
		})
	}
}

func TestCLIApplyRechecksAfterInputs(t *testing.T) {
	for _, fresh := range []bool{true, false} {
		t.Run(map[bool]string{true: "install", false: "upgrade"}[fresh], func(t *testing.T) {
			cfg := &action.Configuration{Releases: storage.Init(driver.NewMemory()), KubeClient: &kubefake.PrintingKubeClient{Out: io.Discard}, Log: func(string, ...interface{}) {}, Capabilities: chartutil.DefaultCapabilities}
			ch := &helmchart.Chart{Metadata: &helmchart.Metadata{Name: "schematic", Version: "0.1.0", APIVersion: helmchart.APIVersionV2, AppVersion: "3-0"}}
			if !fresh {
				if _, err := cliHelmInstall(cfg, ch, "fixture", false, nil); err != nil {
					t.Fatal(err)
				}
			}
			var competitor int
			err := applyCLIRelease(cfg, ch, "fixture", false, 0, nil, func(bool) error {
				if fresh {
					_, err := cliHelmInstall(cfg, ch, "fixture", false, nil)
					if err != nil {
						t.Fatal(err)
					}
				} else {
					_, err := cliHelmUpgrade(cfg, ch, nil)
					if err != nil {
						t.Fatal(err)
					}
				}
				last, err := cfg.Releases.Last("schematic")
				if err != nil {
					t.Fatal(err)
				}
				competitor = last.Version
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), "changed during") {
				t.Fatalf("missing revision refusal: %v", err)
			}
			last, err := cfg.Releases.Last("schematic")
			if err != nil || last.Version != competitor {
				t.Fatalf("mutated concurrent release: %v", err)
			}
		})
	}
}
