// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"cmp"
	"encoding/json"
	"slices"

	"github.com/spf13/cobra"
)

// TenantRoute describes one sign-in rule in the generated tenants/namespace.rego.
// Claim rules compare the provider issuer. Both other rules compare the origin issuer.
type TenantRoute struct {
	Match      string `json:"match"`
	Issuer     string `json:"issuer"`
	ClientID   string `json:"client_id,omitempty"`
	ClaimKey   string `json:"claim_key,omitempty"`
	ClaimValue string `json:"claim_value,omitempty"`
	Namespace  string `json:"namespace"`
}

// TenantRoutingTable returns the tenant sign-in rules in canonical order.
func TenantRoutingTable(cfgDir string) ([]TenantRoute, error) {
	idps, err := LoadTenantIdps(cfgDir)
	if err != nil {
		return nil, err
	}
	var routes []TenantRoute
	for _, idp := range idps {
		route := TenantRoute{Issuer: idp.IssuerURL, Namespace: idp.TenantNamespace}
		if idp.ClaimKey != "" {
			route.Match = "claim"
			route.ClaimKey = idp.ClaimKey
			route.ClaimValue = idp.ClaimValue
		} else {
			route.Match = "issuer_audience"
			route.ClientID = idp.ClientID
		}
		routes = append(routes, route)
	}
	for _, idp := range issuerOnlyBindings(idps) {
		routes = append(routes, TenantRoute{Match: "issuer", Issuer: idp.IssuerURL, Namespace: idp.TenantNamespace})
	}
	slices.SortFunc(routes, func(a, b TenantRoute) int {
		return cmp.Or(cmp.Compare(a.Issuer, b.Issuer), cmp.Compare(a.Match, b.Match),
			cmp.Compare(a.ClientID, b.ClientID), cmp.Compare(a.ClaimKey, b.ClaimKey),
			cmp.Compare(a.ClaimValue, b.ClaimValue))
	})
	return routes, nil
}

var tenantRoutingCmd = &cobra.Command{
	Use:   "tenant-routing",
	Short: "Print the tenant sign-in routing table as JSON Lines",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		routes, err := TenantRoutingTable(resolveConfigDir())
		if err != nil {
			return err
		}
		encoder := json.NewEncoder(cmd.OutOrStdout())
		for _, route := range routes {
			if err := encoder.Encode(route); err != nil {
				return err
			}
		}
		return nil
	},
}
