// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	protoTenantTypes "github.com/tacplus-dev/operator/tacplus/types/common/tenanttypes"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

const (
	fixed  = protoTenantTypes.TenantServiceSelection_TENANT_SERVICE_SELECTION_FIXED
	subset = protoTenantTypes.TenantServiceSelection_TENANT_SERVICE_SELECTION_SUBSET
)

// typedFixtureConfig is deploymentFixtureConfig with a second tenant, globex,
// and two tenant types: home, a protected singleton running tenantecho, and
// team, repeatable, each tenant selecting from tenantecho and mailbox. acme is
// a team selecting tenantecho; globex is the home.
func typedFixtureConfig() *protoOperator.Config {
	cfg := deploymentFixtureConfig()
	cfg.Tenants = append(cfg.Tenants, "globex")
	cfg.TenantIds["globex"] = "e5f6a7b8"
	cfg.TenantTypes = []*protoTenantTypes.TenantType{
		{Name: "home", Singleton: true, Protected: true, Services: []string{"tenantecho"}, Selection: fixed},
		{Name: "team", Services: []string{"tenantecho", "mailbox"}, Selection: subset},
	}
	cfg.TenantTyping = map[string]*protoOperator.TenantTyping{
		"acme":   {TenantType: "team", Services: []string{"tenantecho"}},
		"globex": {TenantType: "home"},
	}
	return cfg
}

// personalFixtureConfig is typedFixtureConfig with a third type, people, a
// protected singleton carrying personal_identity and running no service, and
// its tenant, people (kernel#142).
func personalFixtureConfig() *protoOperator.Config {
	cfg := typedFixtureConfig()
	cfg.Tenants = append(cfg.Tenants, "people")
	cfg.TenantIds["people"] = "peop0001"
	cfg.TenantTypes = append(cfg.TenantTypes, &protoTenantTypes.TenantType{
		Name: "people", Singleton: true, Protected: true, PersonalIdentity: true, Selection: fixed})
	cfg.TenantTyping["people"] = &protoOperator.TenantTyping{TenantType: "people"}
	return cfg
}

// buildKernelConfig builds cfg's deployment and returns node 0's kernel
// bootstrap, as kernel reads it.
func buildKernelConfig(t *testing.T, cfg *protoOperator.Config) *protoKernel.Config {
	t.Helper()
	dc, err := BuildDeployConfigs(writeDeploymentFixture(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	kernel, err := protoKernel.ConfigFromBytes(dc.BootstrapYAMLs[0])
	if err != nil {
		t.Fatal(err)
	}
	return kernel
}

// The tenant types operator.yaml declares are kernel's, as declared, and each
// typed tenant's bootstrap entry carries its type and selection.
func TestTenantTypesRenderIntoKernelConfig(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	cfg := typedFixtureConfig()
	kernel := buildKernelConfig(t, cfg)

	if got, want := kernel.GetTenantTypes(), cfg.GetTenantTypes(); len(got) != len(want) ||
		!proto.Equal(got[0], want[0]) || !proto.Equal(got[1], want[1]) {
		t.Errorf("kernel tenant_types = %v, want %v", got, want)
	}
	tenants := map[string]*protoKernel.BootstrapTenant{}
	for _, tenant := range kernel.GetTenants() {
		tenants[tenant.GetName()] = tenant
	}
	for name, want := range map[string]*protoKernel.BootstrapTenant{
		"acme":   {TenantType: "team", Services: []string{"tenantecho"}},
		"globex": {TenantType: "home"},
	} {
		got, ok := tenants[name]
		if !ok || got.GetTenantType() != want.GetTenantType() || !slices.Equal(got.GetServices(), want.GetServices()) {
			t.Errorf("kernel %s = %v, want type %q selecting %v", name, got, want.GetTenantType(), want.GetServices())
		}
	}
}

// A fleet that declares no tenant types gives kernel none.
func TestNoTenantTypesRenderNone(t *testing.T) {
	kernel := buildKernelConfig(t, deploymentFixtureConfig())
	if len(kernel.GetTenantTypes()) != 0 {
		t.Errorf("kernel tenant_types = %v, want none", kernel.GetTenantTypes())
	}
	for _, tenant := range kernel.GetTenants() {
		if tenant.GetTenantType() != "" {
			t.Errorf("kernel %s has type %q, want none", tenant.GetName(), tenant.GetTenantType())
		}
	}
}

// A bad declaration fails at assembly, not in a kernel pod.
func TestTenantTypesAreValidatedAtAssembly(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	for _, tc := range []struct {
		name   string
		mutate func(*protoOperator.Config)
		want   string
	}{
		{"a service that is not tenant-owned", func(c *protoOperator.Config) {
			c.TenantTypes[1].Services = append(c.TenantTypes[1].Services, "gateway")
		}, `tenant_types: "team": "gateway" is not a tenant-owned service`},
		{"a type declared twice", func(c *protoOperator.Config) {
			c.TenantTypes = append(c.TenantTypes, proto.Clone(c.TenantTypes[1]).(*protoTenantTypes.TenantType))
		}, `tenant_types: "team" is declared twice`},
		{"a type with no selection", func(c *protoOperator.Config) {
			c.TenantTypes[1].Selection = protoTenantTypes.TenantServiceSelection_TENANT_SERVICE_SELECTION_UNSPECIFIED
		}, `tenant_types: "team" has no selection`},
		{"a typing for a tenant the fleet does not have", func(c *protoOperator.Config) {
			c.TenantTyping["initech"] = &protoOperator.TenantTyping{TenantType: "team", Services: []string{"mailbox"}}
		}, `tenant_typing: "initech" is not one of tenants`},
		{"a typing for the reserved restore tenant", func(c *protoOperator.Config) {
			c.Tenants = append(c.Tenants, "restore")
			c.TenantTyping["restore"] = &protoOperator.TenantTyping{TenantType: "team", Services: []string{"mailbox"}}
		}, `tenant_typing: "restore" is reserved and takes no type`},
		{"a personal identity type that is not a singleton", func(c *protoOperator.Config) {
			c.TenantTypes[2].Singleton = false
		}, `tenant_types: "people" carries personal_identity and so must be singleton and protected`},
		{"a personal identity type that is not protected", func(c *protoOperator.Config) {
			c.TenantTypes[2].Protected = false
		}, `tenant_types: "people" carries personal_identity and so must be singleton and protected`},
		{"two personal identity types", func(c *protoOperator.Config) {
			c.TenantTypes[0].PersonalIdentity = true
		}, `tenant_types: home, people all carry personal_identity; at most one type may`},
		{"a personal identity tenant named otherwise", func(c *protoOperator.Config) {
			delete(c.TenantTyping, "people")
			c.TenantTyping["acme"] = &protoOperator.TenantTyping{TenantType: "people"}
		}, `tenant_typing: "acme": tenant type "people" carries personal_identity: its tenant is "people"`},
		{"a personal identity type with no tenant", func(c *protoOperator.Config) {
			c.Tenants = slices.DeleteFunc(c.Tenants, func(t string) bool { return t == "people" })
			delete(c.TenantIds, "people")
			delete(c.TenantTyping, "people")
		}, `tenant_types: "people" carries personal_identity: tenants must list "people", typed "people"`},
		{"a personal identity type named after a reserved tag", func(c *protoOperator.Config) {
			c.TenantTypes[2].Name = "users"
		}, `tenant_types: "users" carries personal_identity, but /tenants/users is not a valid tenant namespace`},
		{"a personal identity type whose namespace is not canonical", func(c *protoOperator.Config) {
			c.TenantTypes[2].Name = "people "
		}, `tenant_types: "people " carries personal_identity, but /tenants/people  is not a valid tenant namespace: it normalises to /tenants/people`},
		{"the personal identity tenant typed as another type", func(c *protoOperator.Config) {
			c.TenantTyping["people"] = &protoOperator.TenantTyping{TenantType: "home"}
		}, `tenant_types: "people" carries personal_identity: tenants must list "people", typed "people"`},
		{"a typing naming an undeclared type", func(c *protoOperator.Config) {
			c.TenantTyping["acme"].TenantType = "customer"
		}, `tenant_typing: "acme": tenant type "customer" is not declared`},
		{"a second tenant of a singleton type", func(c *protoOperator.Config) {
			c.TenantTyping["acme"] = &protoOperator.TenantTyping{TenantType: "home"}
		}, `tenant_typing: tenant type "home" is a singleton but types acme, globex`},
		{"a fixed type's tenant selecting services", func(c *protoOperator.Config) {
			c.TenantTyping["globex"].Services = []string{"tenantecho"}
		}, `tenant_typing: "globex": tenant type "home" is fixed`},
		{"a subset type's tenant selecting none", func(c *protoOperator.Config) {
			c.TenantTyping["acme"].Services = nil
		}, `tenant_typing: "acme": tenant type "team" selects by subset`},
		{"a subset type's tenant selecting a service its type does not allow", func(c *protoOperator.Config) {
			c.TenantTyping["acme"].Services = []string{"profiles"}
		}, `tenant_typing: "acme": tenant type "team" does not allow service "profiles"`},
		{"a subset type's tenant selecting a service twice", func(c *protoOperator.Config) {
			c.TenantTyping["acme"].Services = []string{"mailbox", "mailbox"}
		}, `tenant_typing: "acme": service "mailbox" is selected twice`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := personalFixtureConfig()
			tc.mutate(cfg)
			_, err := BuildDeployConfigs(writeDeploymentFixture(t, cfg))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("BuildDeployConfigs err = %v, want one containing %s", err, tc.want)
			}
		})
	}
}

// A tenant's typing reaches its bootstrap entry even when the entry is
// already listed, and contradicting a type the entry already names fails.
func TestTenantTypingReachesAListedEntry(t *testing.T) {
	cfg := typedFixtureConfig()
	listed := &protoKernel.Config{Tenants: []*protoKernel.BootstrapTenant{{Name: "acme"}}}
	if err := addBootstrapTenants(listed, cfg); err != nil {
		t.Fatal(err)
	}
	if acme := listed.GetTenants()[0]; acme.GetTenantType() != "team" || len(acme.GetServices()) != 1 {
		t.Errorf("listed acme = %v, want type team selecting tenantecho", acme)
	}
	contradicted := &protoKernel.Config{Tenants: []*protoKernel.BootstrapTenant{{Name: "acme", TenantType: "home"}}}
	if err := addBootstrapTenants(contradicted, cfg); err == nil || !strings.Contains(err.Error(), `tenant "acme"`) {
		t.Errorf("addBootstrapTenants err = %v, want a contradiction for acme", err)
	}
}

// The personal identity tenant is an ordinary bootstrap tenant: its type, as
// declared, and the tid the fleet gives it, never a reserved one. Without the
// role nothing named people is rendered (kernel#142).
func TestThePersonalIdentityTenantRendersAsDeclared(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	kernel := buildKernelConfig(t, personalFixtureConfig())
	var people *protoKernel.BootstrapTenant
	for _, tenant := range kernel.GetTenants() {
		if tenant.GetName() == "people" {
			people = tenant
		}
	}
	if people.GetTenantType() != "people" || people.GetTid() != "peop0001" {
		t.Errorf("kernel people = %v, want type people with tid peop0001", people)
	}
	// Its own Stratum, in its own namespace, as any listed tenant's.
	want := []string{
		"stratum-people-0.stratum-people.tac-prod-peop0001.svc.cluster.local:5001",
		"stratum-people-1.stratum-people.tac-prod-peop0001.svc.cluster.local:5001",
		"stratum-people-2.stratum-people.tac-prod-peop0001.svc.cluster.local:5001",
	}
	if !slices.Equal(people.GetStratumSeedMembers(), want) {
		t.Errorf("kernel people stratum_seed_members = %v, want %v", people.GetStratumSeedMembers(), want)
	}
	if got := kernel.GetTenantTypes()[2]; !got.GetPersonalIdentity() {
		t.Errorf("kernel tenant_types[2] = %v, want personal_identity", got)
	}
	for _, tenant := range buildKernelConfig(t, typedFixtureConfig()).GetTenants() {
		if tenant.GetName() == "people" {
			t.Errorf("kernel bootstrap tenants include %v with no personal identity type declared", tenant)
		}
	}
}
