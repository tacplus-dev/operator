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
