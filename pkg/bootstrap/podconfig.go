// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"fmt"

	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	"github.com/tacplus-dev/operator/pkg/helm"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// listensOnAdvertisedHost are the services whose bootstrap's listen_address
// names their pod as advertise_host does. Their Java chassis advertised
// listen_address.host before tacplus#1061, and its hostname when that was
// 0.0.0.0, which kernel refused or no tenant namespace resolved (#61:
// stratum-alpha-0, eventbus0); their gRPC server binds the port on every
// address all the same. Kept as it was: advertise_host now says the same.
var listensOnAdvertisedHost = map[string]bool{
	"eventbus":         true,
	stratumServiceName: true,
}

// buildPodConfigs renders one bootstrap per pod the chart renders for cfg
// (helm.Generator.BootstrapPods), from its service's base in bases, keyed as
// the chart reads it. gateways, when not 0, is the gateway replica count in
// place of topology.gateway_nodes (buildDeployConfigs).
func buildPodConfigs(cfg *protoOperator.Config, gateways int32, bases map[string][]byte) (map[string][]byte, error) {
	if gateways != 0 {
		cfg = proto.Clone(cfg).(*protoOperator.Config)
		if cfg.Topology == nil {
			cfg.Topology = &protoOperator.Topology{}
		}
		cfg.Topology.GatewayNodes = gateways
	}
	tenantOwned, err := tenantOwnedServices()
	if err != nil {
		return nil, fmt.Errorf("reading tenant-owned services from registry: %w", err)
	}
	pinnedTenant, err := pinnedTenantServices()
	if err != nil {
		return nil, fmt.Errorf("reading pinned-tenant services from registry: %w", err)
	}
	out := map[string][]byte{}
	for _, pod := range helm.New("", "", nil, tenantOwned, pinnedTenant).BootstrapPods(cfg) {
		base, ok := bases[pod.Service]
		if !ok {
			return nil, fmt.Errorf("the chart renders %s (%s) but no bootstrap is built for service %q", pod.ConfigKey, pod.Workload, pod.Service)
		}
		data, err := podConfig(base, pod)
		if err != nil {
			return nil, fmt.Errorf("building %s's bootstrap: %w", pod.ConfigKey, err)
		}
		out[pod.ConfigKey] = data
	}
	return out, nil
}

// podConfig is base, a service's bootstrap, with pod's own fields set:
// advertise_host, the cluster FQDN the pod is reached at (tacplus#1061: every
// chassis advertises it in its health, and reads no environment variable for
// it); instance_id, a StatefulSet member's pod name; and, for a service that
// listensOnAdvertisedHost, listen_address.host.
func podConfig(base []byte, pod helm.BootstrapPod) ([]byte, error) {
	var fields map[string]any
	if err := yaml.Unmarshal(base, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		fields = map[string]any{}
	}
	fields["advertise_host"] = pod.AdvertiseHost
	if pod.InstanceID != "" {
		fields["instance_id"] = pod.InstanceID
	}
	if listensOnAdvertisedHost[pod.Service] {
		listen, ok := fields["listen_address"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("service %s's bootstrap has no listen_address to name its pod in", pod.Service)
		}
		listen["host"] = pod.AdvertiseHost
	}
	return yaml.Marshal(fields)
}
