// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"errors"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"

	"github.com/tacplus-dev/operator/pkg/deployment"
	"github.com/tacplus-dev/operator/pkg/helm"
	protoTenantTypes "github.com/tacplus-dev/operator/tacplus/types/common/tenanttypes"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// freshFleetRender runs only after full document validation (including tenant
// image pins). Keep declarations in Kernel's bootstrap. Only the Helm rendering
// copy omits the inventory, so ordinary installs cannot silently lose tenants.
func freshFleetRender(g *helm.Generator, dc *DeployConfigs, want kernelReceipt, manifest string) (*helm.Charts, map[string]any, error) {
	cfg := dc.Cfg
	if len(dc.BootstrapYAMLs) != 1 || cfg.GetDeployment() == "" || deployment.PlatformNamespace(cfg) != want.namespace {
		return nil, nil, errors.New("expected one deployment Kernel bootstrap")
	}
	k, err := protoKernel.ConfigFromBytes(dc.BootstrapYAMLs[0])
	if err != nil || strings.TrimSpace(want.cluster) == "" || k.GetClusterId() != want.cluster ||
		!validInstallationID(want.installation) || !validInstallationID(want.volumeUID) ||
		k.GetInstallation().GetInstallationId() != want.installation || k.GetInstallation().GetVolumeId() != want.volumeUID {
		return nil, nil, errors.New("Kernel bootstrap does not match installation")
	}
	// A fresh Kernel has no existing records from which to infer a missing type.
	declared := helm.StratumTenants(cfg)
	if len(k.GetTenants()) != len(declared) ||
		!slices.EqualFunc(k.GetTenantTypes(), cfg.GetTenantTypes(), func(a, b *protoTenantTypes.TenantType) bool { return proto.Equal(a, b) }) {
		return nil, nil, errors.New("incomplete Kernel bootstrap inventory")
	}
	groups, err := tenantWorkloads(cfg, manifest)
	if err != nil {
		return nil, nil, err
	}
	remaining := make(map[string]bool, len(declared))
	for _, name := range declared {
		remaining[name] = true
	}
	for _, t := range k.GetTenants() {
		name := t.GetName()
		typing := cfg.GetTenantTyping()[name]
		if !remaining[name] || t.GetTid() == "" || cfg.GetTenantIds()[name] != t.GetTid() ||
			t.GetTenantType() == "" || t.GetTenantType() != typing.GetTenantType() ||
			!slices.Equal(t.GetServices(), typing.GetServices()) ||
			!slices.Equal(t.GetStratumSeedMembers(), helm.StratumSeedMembers(cfg, name)) {
			return nil, nil, errors.New("unexpected Kernel bootstrap tenant")
		}
		docs := groups[t.GetTid()]
		if len(docs) == 0 {
			return nil, nil, errors.New("missing tenant workload group")
		}
		t.Workloads = nil
		for _, doc := range docs {
			t.Workloads = append(t.Workloads, &protoKernel.BootstrapWorkload{ManifestYaml: doc})
		}
		if err := protoKernel.ValidateBootstrapTenant(t); err != nil {
			return nil, nil, errors.New("invalid tenant bootstrap resources")
		}
		delete(remaining, name)
	}
	k.TenantNamespaceDeployment = cfg.GetDeployment()
	bootstrap, err := protoKernel.ConfigToYAML(k)
	if err != nil {
		return nil, nil, err
	}
	if len(bootstrap) > corev1.MaxSecretSize {
		return nil, nil, errors.New("Kernel bootstrap exceeds the Kubernetes Secret size limit")
	}
	fleet := proto.Clone(cfg).(*protoOperator.Config)
	fleet.Tenants, fleet.TenantIds, fleet.TenantTyping = nil, nil, nil
	g = g.WithKernelConfig(dc.Kernel).ForFreshFleet()
	charts, err := g.Generate(fleet, 0, false)
	if err != nil {
		return nil, nil, err
	}
	projected := DeployConfigs{BootstrapYAMLs: [][]byte{bootstrap}, PodConfigs: map[string][]byte{}}
	for _, pod := range g.BootstrapPods(fleet) {
		data := dc.PodConfigs[pod.ConfigKey]
		if len(data) == 0 {
			return nil, nil, errors.New("missing fleet pod bootstrap")
		}
		projected.PodConfigs[pod.ConfigKey] = data
	}
	return charts, ServiceConfigValues(&projected), nil
}
