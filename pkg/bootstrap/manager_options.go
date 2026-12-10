// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// Confine the cache to the namespaces the operator actually manages. Otherwise
// informers list and watch workloads cluster-wide, beyond the namespaced Role.
// Cluster-scoped types (nodes) still use the cluster-wide informer.
func managerOptions(scheme *runtime.Scheme, operatorNS, targetNS string) manager.Options {
	return manager.Options{
		Scheme:                  scheme,
		LeaderElection:          true,
		LeaderElectionID:        "schematic-operator-leader",
		LeaderElectionNamespace: targetNS,
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{
				operatorNS: {},
				targetNS:   {},
			},
		},
		// A cached GET would list and watch every Secret, including uni-config
		// and Helm releases. The Role grants no Secret watch.
		Client: client.Options{
			Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}},
		},
	}
}
