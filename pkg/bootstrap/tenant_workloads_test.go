// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/tacplus-dev/operator/pkg/deployment"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

func TestTenantWorkloads(t *testing.T) {
	cfg := &protoOperator.Config{
		Deployment: "prod",
		Topology:   &protoOperator.Topology{AppServices: map[string]int32{"coop": 1}},
		Fqdn:       "config-marker.example.com",
		Tenants:    []string{"acme", "globex"},
		TenantIds:  map[string]string{"acme": "a1b2c3d4", "globex": "b2c3d4e5"},
	}
	acme := deployment.TenantNamespaceOf(cfg, "acme")
	globex := deployment.TenantNamespaceOf(cfg, "globex")
	doc := func(version, kind, ns, name string) string {
		return fmt.Sprintf("apiVersion: %s\nkind: %s\nmetadata:\n  namespace: %s\n  name: %s\n  annotations:\n    note: manifest-marker", version, kind, ns, name)
	}

	// Lexical kind, then name. The same name can occur in other kinds or namespaces.
	want := map[string][]string{
		"a1b2c3d4": {
			doc("v1", "ConfigMap", acme, "settings") + "\ndata:\n  mode: test",
			doc("apps/v1", "Deployment", acme, "api"),
			doc("policy/v1", "PodDisruptionBudget", acme, "api"),
			doc("v1", "Service", acme, "api"),
			doc("v1", "Service", acme, "web"),
			doc("v1", "ServiceAccount", acme, "api"),
			doc("apps/v1", "StatefulSet", acme, "store"),
		},
		"b2c3d4e5": {doc("v1", "Service", globex, "api")},
	}
	docs := slices.Concat(want["a1b2c3d4"], want["b2c3d4e5"])
	docs = append(docs, doc("v1", "Service", deployment.PlatformNamespace(cfg), "api"))
	for _, order := range []string{"forward", "reverse"} {
		got, err := tenantWorkloads(cfg, strings.Join(docs, "\n---\n"))
		if err != nil || len(got) != len(want) {
			t.Fatalf("%s: expected two tenant groups, got %d, error %v", order, len(got), err)
		}
		for id, expected := range want {
			if !slices.Equal(got[id], expected) {
				t.Fatalf("%s: unexpected tenant documents or order", order)
			}
		}
		slices.Reverse(docs)
	}

	t.Run("duplicate tenant ID", func(t *testing.T) {
		invalid := &protoOperator.Config{Deployment: "prod", Tenants: cfg.Tenants, TenantIds: map[string]string{"acme": "a1b2c3d4", "globex": "a1b2c3d4"}}
		if _, err := tenantWorkloads(invalid, doc("v1", "Service", acme, "api")); err == nil {
			t.Fatal("accepted overlapping tenant IDs")
		}
	})
	cm := doc("v1", "ConfigMap", acme, "settings")
	for name, manifest := range map[string]string{
		"coop Role":             cm + "\n---\n" + doc("rbac.authorization.k8s.io/v1", "Role", acme, "coop-pigeons"),
		"coop RoleBinding":      cm + "\n---\n" + doc("rbac.authorization.k8s.io/v1", "RoleBinding", acme, "coop-pigeons"),
		"coop-acme Role":        cm + "\n---\n" + doc("rbac.authorization.k8s.io/v1", "Role", acme, "coop-acme-pigeons"),
		"coop-acme RoleBinding": cm + "\n---\n" + doc("rbac.authorization.k8s.io/v1", "RoleBinding", acme, "coop-acme-pigeons"),
		"unrelated role":        doc("rbac.authorization.k8s.io/v1", "Role", acme, "extra"),
		"missing namespace":     doc("v1", "Service", "", "api"),
		"missing name":          doc("v1", "Service", acme, ""),
		"unexpected namespace":  doc("v1", "Service", "elsewhere", "api"),
		"undeclared restore":    doc("v1", "Service", deployment.TenantNamespaceOf(cfg, deployment.RestoreTenant), "api"),
		"duplicate identity":    cm + "\n---\n" + cm + "\ndata:\n  mode: changed",
		"unsupported kind":      doc("batch/v1", "Job", acme, "task"),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := tenantWorkloads(cfg, manifest)
			if err == nil {
				t.Fatal("expected rejection")
			}
			if strings.Contains(err.Error(), "manifest-marker") || strings.Contains(err.Error(), cfg.Fqdn) {
				t.Fatal("error exposed manifest or config content")
			}
		})
	}
}
