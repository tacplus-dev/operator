// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"slices"
	"testing"

	"github.com/tacplus-dev/operator/pkg/helm"
)

func TestTypedTenantWorkloadsAndDelegates(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	g, err := newGenerator()
	if err != nil {
		t.Fatal(err)
	}
	cfg := personalFixtureConfig()
	cfg.Topology.AppServices = map[string]int32{"tenantecho": 1}
	for _, tc := range []struct {
		selection string
		want      []string
	}{
		{"tenantecho", []string{"acme", "globex"}},
		{"mailbox", []string{"globex"}},
	} {
		t.Run(tc.selection, func(t *testing.T) {
			cfg.TenantTyping["acme"].Services = []string{tc.selection}
			var pods, delegates, wantPods []string
			for _, tenant := range tc.want {
				wantPods = append(wantPods, helm.TenantInstanceName("tenantecho", tenant))
			}
			for _, pod := range g.BootstrapPods(cfg) {
				if pod.Service == "tenantecho" {
					pods = append(pods, pod.Workload)
				}
			}
			instances, err := DeployedServiceInstances(cfg)
			if err != nil {
				t.Fatal(err)
			}
			for _, inst := range instances {
				if inst.Service == "tenantecho" {
					delegates = append(delegates, inst.Tenant)
				}
			}
			if !slices.Equal(pods, wantPods) || !slices.Equal(delegates, tc.want) {
				t.Fatalf("pods %v and delegates %v, want %v and %v", pods, delegates, wantPods, tc.want)
			}
		})
	}
}
