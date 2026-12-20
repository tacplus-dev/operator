// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/tacplus-dev/operator/pkg/helm"
)

// A pod's bootstrap is its service's with the pod's own fields set and
// nothing else changed: the round trip through YAML keeps every other field,
// value and type of every base the operator builds.
func TestPodConfigChangesOnlyThePodsOwnFields(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho")
	dc, err := BuildDeployConfigs(writeDeploymentFixture(t, podBootstrapFixtureConfig()))
	if err != nil {
		t.Fatal(err)
	}
	if len(dc.PodConfigs) == 0 {
		t.Fatal("no pod config rendered")
	}
	// Every pod of a service, its own fields removed, is the same bootstrap.
	bySvc := map[string]map[string]any{}
	g := helm.New("", "", nil, map[string]bool{"tenantecho": true}, nil)
	for _, pod := range g.BootstrapPods(dc.Cfg) {
		data, ok := dc.PodConfigs[pod.ConfigKey]
		if !ok {
			t.Errorf("no config for %s", pod.ConfigKey)
			continue
		}
		var fields map[string]any
		if err := yaml.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		delete(fields, "advertise_host")
		delete(fields, "instance_id")
		if listensOnAdvertisedHost[pod.Service] {
			listen := fields["listen_address"].(map[string]any)
			if listen["host"] != pod.AdvertiseHost {
				t.Errorf("%s listen_address.host = %v, want %s", pod.ConfigKey, listen["host"], pod.AdvertiseHost)
			}
			delete(listen, "host")
		}
		if have, ok := bySvc[pod.Service]; ok && !reflect.DeepEqual(have, fields) {
			t.Errorf("%s's bootstrap differs from its service's other pods' in more than its own fields", pod.ConfigKey)
		}
		bySvc[pod.Service] = fields
	}

	base := []byte("listen_address: {}\nendpoints:\n- host: kernel-0.kernel.tac-prod.svc.cluster.local\n  port: 5000\nlogger:\n  level: info\nk8s_token_file: /var/run/x\nmax: 10\nflag: true\nport_like: \"8443\"\n")
	got, err := podConfig(base, helm.BootstrapPod{Service: "stratum", AdvertiseHost: "stratum-acme-0.stratum-acme.tac-prod-a1b2c3d4.svc.cluster.local", InstanceID: "stratum-acme-0"})
	if err != nil {
		t.Fatal(err)
	}
	var want, have map[string]any
	if err := yaml.Unmarshal(base, &want); err != nil {
		t.Fatal(err)
	}
	want["advertise_host"] = "stratum-acme-0.stratum-acme.tac-prod-a1b2c3d4.svc.cluster.local"
	want["listen_address"] = map[string]any{"host": want["advertise_host"]}
	want["instance_id"] = "stratum-acme-0"
	if err := yaml.Unmarshal(got, &have); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(have, want) {
		t.Errorf("podConfig = %v, want %v", have, want)
	}
	if _, err := podConfig([]byte("logger: {}\n"), helm.BootstrapPod{Service: "eventbus", AdvertiseHost: "eventbus0.tac-prod.svc.cluster.local"}); err == nil {
		t.Error("an eventbus bootstrap with no listen_address to name its replica in is accepted")
	}
}

// The reconciler renders as many gateways as the cluster has nodes when
// topology.gateway_nodes is 0 (helm.GatewayReplicas): each has a bootstrap of
// its own, or it starts with an empty one.
func TestProviderRendersABootstrapForEveryGatewayTheChartRenders(t *testing.T) {
	cfg := deploymentFixtureConfig()
	cfg.Deployment = ""
	cfg.Namespace = "schematic"
	cfg.Topology.GatewayNodes = 0
	sc, err := NewServiceConfigProvider(writeDeploymentFixture(t, cfg), nil)(helm.GatewayReplicas(cfg, 3))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		key := fmt.Sprintf("gateway%d", i)
		entry, ok := sc.Values[key].(map[string]interface{})
		if !ok || entry["config"] == "" {
			t.Errorf("no %s bootstrap: keys %v", key, valKeys(sc.Values))
		}
	}
	if _, ok := sc.Values["gateway3"]; ok {
		t.Error("a bootstrap for a fourth gateway of three")
	}
}

// apply --bundle --gateways N with a bundle built for fewer gateways would
// start the others on an empty bootstrap: refused, naming them.
func TestApplyRefusesValuesMissingAPodsBootstrap(t *testing.T) {
	cfg := deploymentFixtureConfig()
	dc, err := BuildDeployConfigs(writeDeploymentFixture(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	g := helm.New("", "", nil, nil, nil)
	values := ServiceConfigValues(dc)
	if err := checkPodConfigs(g, dc.Cfg, values); err != nil {
		t.Errorf("values built for the topology refused: %v", err)
	}
	cfg.Topology.GatewayNodes = 2
	err = checkPodConfigs(g, cfg, values)
	if err == nil || !strings.Contains(err.Error(), "gateway1") {
		t.Errorf("err = %v, want gateway1's missing bootstrap named", err)
	}
}
