// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"errors"

	"helm.sh/helm/v3/pkg/releaseutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8syaml "sigs.k8s.io/yaml"

	"github.com/tacplus-dev/operator/pkg/deployment"
	"github.com/tacplus-dev/operator/pkg/helm"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// tenantWorkloads groups rendered tenant resources by permanent tenant ID.
// Keep the original documents, ordered by kind and name within each tenant.
func tenantWorkloads(cfg *protoOperator.Config, manifest string) (map[string][]string, error) {
	if cfg.GetDeployment() == "" || deployment.Validate(cfg) != nil {
		return nil, errors.New("invalid tenant deployment")
	}
	tenants := map[string]string{}
	for _, tenant := range helm.StratumTenants(cfg) {
		tenants[deployment.TenantNamespaceOf(cfg, tenant)] = tenant
	}
	groups := map[string]map[string]string{}
	for _, raw := range releaseutil.SplitManifests(manifest) {
		var obj metav1.PartialObjectMetadata
		if k8syaml.Unmarshal([]byte(raw), &obj) != nil || obj.Name == "" {
			return nil, errors.New("invalid rendered object")
		}
		if obj.Namespace == deployment.PlatformNamespace(cfg) {
			continue
		}
		tenant := tenants[obj.Namespace]
		id := cfg.GetTenantIds()[tenant]
		if id == "" {
			return nil, errors.New("unexpected workload namespace")
		}
		switch obj.APIVersion + "/" + obj.Kind {
		case "v1/Service", "v1/ServiceAccount", "v1/ConfigMap", "apps/v1/Deployment", "apps/v1/StatefulSet", "policy/v1/PodDisruptionBudget":
		case "rbac.authorization.k8s.io/v1/Role", "rbac.authorization.k8s.io/v1/RoleBinding":
			// The chart emits namespace-local permissions for Coop's pigeon jobs.
			if cfg.GetTopology().GetAppServices()[helm.CoopServiceName] == 0 ||
				(obj.Name != helm.CoopServiceName+"-pigeons" && obj.Name != helm.TenantInstanceName(helm.CoopServiceName, tenant)+"-pigeons") {
				return nil, errors.New("unexpected tenant role")
			}
		default:
			return nil, errors.New("unsupported tenant object")
		}
		if groups[id] == nil {
			groups[id] = map[string]string{}
		}
		key := obj.Kind + "/" + obj.Name
		if _, ok := groups[id][key]; ok {
			return nil, errors.New("duplicate tenant object")
		}
		groups[id][key] = raw
	}
	out := map[string][]string{}
	for id, group := range groups {
		for _, key := range sortedKeys(group) {
			out[id] = append(out[id], group[key])
		}
	}
	return out, nil
}
