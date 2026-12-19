// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/tacplus-dev/operator/pkg/deployment"
	protoTenantTypes "github.com/tacplus-dev/operator/tacplus/types/common/tenanttypes"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// validateTenantTypes checks, at assembly, the tenant types operator.yaml
// declares (tenant_types, tacplus#1273) and the tenants it types with them
// (tenant_typing), so a bad declaration fails here and not in a kernel pod:
// each type is declared once, with a selection, offering tenant-owned
// services of this fleet; each typing types a tenant of tenants (never the
// reserved people or restore) with a declared type, a selection that type
// allows, and a singleton type's tenant once. Kernel checks the same when it
// starts, and alone knows which tenants it already holds.
func validateTenantTypes(cfg *protoOperator.Config) error {
	tenantOwned, err := TenantOwnedServices()
	if err != nil {
		return err
	}
	declared := make(map[string]*protoTenantTypes.TenantType, len(cfg.GetTenantTypes()))
	var errs []error
	for _, tt := range cfg.GetTenantTypes() {
		if declared[tt.GetName()] != nil {
			errs = append(errs, fmt.Errorf("tenant_types: %q is declared twice", tt.GetName()))
		}
		declared[tt.GetName()] = tt
		if tt.GetSelection() == protoTenantTypes.TenantServiceSelection_TENANT_SERVICE_SELECTION_UNSPECIFIED {
			errs = append(errs, fmt.Errorf("tenant_types: %q has no selection", tt.GetName()))
		}
		for _, svc := range tt.GetServices() {
			if !tenantOwned[svc] {
				errs = append(errs, fmt.Errorf("tenant_types: %q: %q is not a tenant-owned service of this fleet", tt.GetName(), svc))
			}
		}
	}
	typedAs := map[string][]string{}
	for tenant, typing := range cfg.GetTenantTyping() {
		if tenant == deployment.PeopleTenant || tenant == deployment.RestoreTenant {
			errs = append(errs, fmt.Errorf("tenant_typing: %q is reserved and takes no type", tenant))
			continue
		}
		if !slices.Contains(cfg.GetTenants(), tenant) {
			errs = append(errs, fmt.Errorf("tenant_typing: %q is not one of tenants", tenant))
		}
		tt := declared[typing.GetTenantType()]
		if tt == nil {
			errs = append(errs, fmt.Errorf("tenant_typing: %q: tenant type %q is not declared in tenant_types", tenant, typing.GetTenantType()))
			continue
		}
		typedAs[tt.GetName()] = append(typedAs[tt.GetName()], tenant)
		if problem := refusedSelection(tt, typing.GetServices()); problem != "" {
			errs = append(errs, fmt.Errorf("tenant_typing: %q: %s", tenant, problem))
		}
	}
	for name, tenants := range typedAs {
		if declared[name].GetSingleton() && len(tenants) > 1 {
			slices.Sort(tenants)
			errs = append(errs, fmt.Errorf("tenant_typing: tenant type %q is a singleton but types %s", name, strings.Join(tenants, ", ")))
		}
	}
	// Map order is random: one order, so one message, for one config.
	slices.SortFunc(errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return errors.Join(errs...)
}

// refusedSelection says why services is not a selection tt allows, or "".
// A FIXED type's tenant selects none; a SUBSET type's selects one or more of
// the type's services, each once.
func refusedSelection(tt *protoTenantTypes.TenantType, services []string) string {
	if tt.GetSelection() != protoTenantTypes.TenantServiceSelection_TENANT_SERVICE_SELECTION_SUBSET {
		if len(services) > 0 {
			return fmt.Sprintf("tenant type %q is fixed: its tenants select no services", tt.GetName())
		}
		return ""
	}
	if len(services) == 0 {
		return fmt.Sprintf("tenant type %q selects by subset: select at least one of %v", tt.GetName(), tt.GetServices())
	}
	seen := map[string]bool{}
	for _, svc := range services {
		if !slices.Contains(tt.GetServices(), svc) {
			return fmt.Sprintf("tenant type %q does not allow service %q", tt.GetName(), svc)
		}
		if seen[svc] {
			return fmt.Sprintf("service %q is selected twice", svc)
		}
		seen[svc] = true
	}
	return ""
}
