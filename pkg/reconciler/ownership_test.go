// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"testing"
	"time"

	"go.uber.org/zap"
	helmrelease "helm.sh/helm/v3/pkg/release"
)

func TestRefuseOwnershipChange(t *testing.T) {
	for _, tc := range []string{"mixed-to-fleet", "fleet-to-mixed", "unknown"} {
		t.Run(tc, func(t *testing.T) {
			latest := completedRevision(1, time.Now())
			latest.Chart.Metadata.AppVersion = "3-0"
			next := generatedTestChart(t)
			next.Metadata.AppVersion = "3-0"
			switch tc {
			case "mixed-to-fleet":
				next.Metadata.Annotations = map[string]string{"tacplus.dev/ownership": "fleet-v1"}
			case "fleet-to-mixed":
				latest.Chart.Metadata.Annotations = map[string]string{"tacplus.dev/ownership": "fleet-v1"}
			case "unknown":
				latest.Chart.Metadata.Annotations = map[string]string{"tacplus.dev/ownership": "fleet-v2"}
			}
			cfg := stalePendingReleaseStorage(t, latest)
			if _, err := LatestOrdinaryRelease(cfg, next); err == nil {
				t.Error("permitted release ownership change")
			}
		})
	}
}

// The takeover goes one way: a fleet-v1 chart never upgrades a release, not
// even the bound fleet-v1 release an ordinary chart could take over.
func TestTakeoverNeedsAnOrdinaryChart(t *testing.T) {
	vals := map[string]interface{}{"kernel0": map[string]interface{}{"config": "installation:\n  installation_id: 0abca429-c61d-4139-9351-ea885cca634f\n  volume_id: fb761a21-0c83-4e60-b2f9-4bd856ca936f\n"}}
	owned := map[string]string{"tacplus.dev/ownership": "fleet-v1"}
	installed := releaseRevision(1, helmrelease.StatusDeployed, time.Now())
	installed.Chart.Metadata.AppVersion, installed.Chart.Metadata.Annotations, installed.Config = "3-0", owned, vals
	cfg := stalePendingReleaseStorage(t, installed)
	next := generatedTestChart(t)
	next.Metadata.AppVersion = "3-0"
	if _, takeover, err := latestRelease(cfg, next, installed.Namespace, vals); err != nil || !takeover {
		t.Fatalf("an ordinary chart may take over: %v", err)
	}
	next.Metadata.Annotations = owned
	if _, takeover, err := latestRelease(cfg, next, installed.Namespace, vals); err == nil || takeover {
		t.Error("a fleet-v1 chart may upgrade the release")
	}
	next.Metadata.Annotations, next.Metadata.AppVersion, installed.Chart.Metadata.AppVersion = nil, "", ""
	if err := cfg.Releases.Update(installed); err != nil {
		t.Fatal(err)
	}
	if _, takeover, err := latestRelease(cfg, next, installed.Namespace, vals); err == nil || takeover {
		t.Error("a chart of no release line may take over")
	}
}

func TestInstalledKernelNamespaceOwnershipBlocksTakeover(t *testing.T) {
	const binding = "installation:\n  installation_id: 0abca429-c61d-4139-9351-ea885cca634f\n  volume_id: fb761a21-0c83-4e60-b2f9-4bd856ca936f\n"
	legacy := map[string]any{"kernel0": map[string]any{"config": binding}}
	enabled := map[string]any{"kernel0": map[string]any{"config": binding + "tenant_namespace_deployment: prod\n"}}
	installed := releaseRevision(1, helmrelease.StatusDeployed, time.Now())
	installed.Chart.Metadata.Annotations = map[string]string{"tacplus.dev/ownership": "fleet-v1"}
	installed.Chart.Metadata.AppVersion, installed.Config = "3-0", legacy
	next := generatedTestChart(t)
	next.Metadata.AppVersion = "3-0"
	cfg := stalePendingReleaseStorage(t, installed)
	if _, takeover, err := latestRelease(cfg, next, installed.Namespace, legacy); err != nil || !takeover {
		t.Fatalf("bound legacy fleet refused: %v", err)
	}
	// Change only tenant_namespace_deployment on the installed revision.
	installed.Config = enabled
	if err := cfg.Releases.Update(installed); err != nil {
		t.Fatal(err)
	}
	if _, takeover, err := latestRelease(cfg, next, installed.Namespace, legacy); err == nil || takeover {
		t.Fatal("took over a fleet with Kernel namespace ownership")
	}
}

func TestInterruptedLegacyTakeoverRequiresOrdinaryValues(t *testing.T) {
	const binding = "installation:\n  installation_id: 0abca429-c61d-4139-9351-ea885cca634f\n  volume_id: fb761a21-0c83-4e60-b2f9-4bd856ca936f\n"
	legacy := map[string]any{"kernel0": map[string]any{"config": binding}}
	enabled := map[string]any{"kernel0": map[string]any{"config": binding + "tenant_namespace_deployment: prod\n"}}
	installed := completedRevision(1, time.Now())
	installed.Chart.Metadata.Annotations = map[string]string{"tacplus.dev/ownership": "fleet-v1"}
	installed.Chart.Metadata.AppVersion, installed.Config = "3-0", legacy
	cut := releaseRevision(2, helmrelease.StatusPendingUpgrade, time.Now())
	cut.Chart.Metadata.AppVersion, cut.Config = "3-0", legacy
	cfg := stalePendingReleaseStorage(t, installed, cut)
	if _, err := LatestOrdinaryRelease(cfg, cut.Chart); err == nil {
		t.Fatal("CLI bypassed the legacy takeover checks")
	}
	if _, takeover, err := latestRelease(cfg, cut.Chart, installed.Namespace, legacy); err != nil || !takeover {
		t.Fatalf("matching legacy takeover refused: %v", err)
	}
	if _, takeover, err := latestRelease(cfg, cut.Chart, installed.Namespace, enabled); err == nil || takeover {
		t.Fatal("enabled provisioning during a legacy takeover")
	}
	cut.Config = enabled
	if err := cfg.Releases.Update(cut); err != nil {
		t.Fatal(err)
	}
	if _, takeover, err := latestRelease(cfg, cut.Chart, installed.Namespace, legacy); err == nil || takeover {
		t.Fatal("allowed replay of a takeover that enables provisioning")
	}
}

// A later upgrade cut short between Helm's last two writes leaves no revision
// deployed. It is an ordinary one to recover, not the takeover once more.
func TestTakeoverEndsWithACompletedUpgrade(t *testing.T) {
	vals := map[string]interface{}{"kernel0": map[string]interface{}{"config": "installation:\n  installation_id: 0abca429-c61d-4139-9351-ea885cca634f\n  volume_id: fb761a21-0c83-4e60-b2f9-4bd856ca936f\n"}}
	installed := releaseRevision(1, helmrelease.StatusSuperseded, time.Now())
	installed.Info.Description = "Install complete"
	taken := releaseRevision(2, helmrelease.StatusSuperseded, time.Now())
	taken.Info.Description = "Upgrade complete"
	cut := releaseRevision(3, helmrelease.StatusPendingUpgrade, time.Now())
	for _, rel := range []*helmrelease.Release{installed, taken, cut} {
		rel.Chart.Metadata.AppVersion, rel.Config = "3-0", vals
	}
	installed.Chart.Metadata.Annotations = map[string]string{"tacplus.dev/ownership": "fleet-v1"}
	next := generatedTestChart(t)
	next.Metadata.AppVersion = "3-0"
	latest, takeover, err := latestRelease(stalePendingReleaseStorage(t, installed, taken, cut), next, installed.Namespace, vals)
	if err != nil || takeover || latest.Version != 3 {
		t.Errorf("revision %v is a takeover: %v (%v)", latest, takeover, err)
	}
	// Helm only logs a failure to supersede the installer's revision.
	installed.Info.Status, taken.Info.Status = helmrelease.StatusDeployed, helmrelease.StatusDeployed
	if _, takeover, _ := latestRelease(stalePendingReleaseStorage(t, installed, taken), next, installed.Namespace, vals); takeover {
		t.Error("a deployed ordinary revision is a takeover")
	}
}

func TestLegacyRecoveryRefusesFleet(t *testing.T) {
	stale := time.Now().Add(-StalePendingReleaseAge - time.Minute)
	for _, tc := range []string{"first", "pending", "target", "both"} {
		t.Run(tc, func(t *testing.T) {
			cfg := stalePendingReleaseStorage(t)
			latest := releaseRevision(1, helmrelease.StatusPendingInstall, stale)
			if tc != "first" {
				prior := completedRevision(1, stale)
				prior.Chart.Metadata.AppVersion = "3-0"
				if tc == "target" || tc == "both" {
					prior.Chart.Metadata.Annotations = map[string]string{"tacplus.dev/ownership": "fleet-v1"}
				}
				if err := cfg.Releases.Create(prior); err != nil {
					t.Fatal(err)
				}
				latest = releaseRevision(2, helmrelease.StatusPendingUpgrade, stale)
			}
			latest.Chart.Metadata.AppVersion = "3-0"
			if tc != "target" {
				latest.Chart.Metadata.Annotations = map[string]string{"tacplus.dev/ownership": "fleet-v1"}
			}
			if err := cfg.Releases.Create(latest); err != nil {
				t.Fatal(err)
			}
			if changed, err := RecoverStalePendingRelease(cfg, releaseName, zap.NewNop()); err == nil || changed {
				t.Errorf("unexpected recovery %t, %v", changed, err)
			}
			got, err := cfg.Releases.Last(releaseName)
			if err != nil || got.Version != latest.Version || !got.Info.Status.IsPending() {
				t.Fatal("legacy recovery altered an owner-controlled release")
			}
		})
	}
}
