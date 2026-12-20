package bootstrap

import (
	"context"
	"slices"
	"testing"

	"github.com/tacplus-dev/operator/pkg/reconciler"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDirectoryLifecycle(t *testing.T) {
	cfg := deploymentFixtureConfig()
	dir := writeDeploymentFixture(t, cfg)
	var next *protoKernel.TenantDirectorySnapshot
	var failure error
	calls := 0
	k := &kernelConfigState{fetch: func(ctx context.Context) (*protoKernel.TenantDirectorySnapshot, error) {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("unbounded read")
		}
		return next, failure
	}}
	provider := newServiceConfigProvider(dir, k.Records, true)
	active := protoKernel.TenantStatus_TENANT_STATUS_ACTIVE
	zeta := &protoKernel.TenantDirectoryEntry{Name: "zeta", Tid: "z1y2x3w4", Status: active}
	beta := &protoKernel.TenantDirectoryEntry{Name: "beta", Tid: "b1y2x3w4", Status: active}
	both := &protoKernel.TenantDirectorySnapshot{Ready: true, Tenants: []*protoKernel.TenantDirectoryEntry{zeta, beta}}
	bootstrap := func(tid string) *protoKernel.TenantDirectorySnapshot {
		return &protoKernel.TenantDirectorySnapshot{Ready: true, Tenants: []*protoKernel.TenantDirectoryEntry{
			{Name: "acme", Tid: tid, Status: active},
		}}
	}
	empty := &protoKernel.TenantDirectorySnapshot{Ready: true}
	for index, tc := range []struct {
		name     string
		snapshot *protoKernel.TenantDirectorySnapshot
		err      error
		ready    bool
		names    []string
	}{
		{"cold", nil, nil, false, nil},
		{"unavailable", nil, status.Error(codes.Unavailable, "offline"), false, nil},
		{"incomplete", &protoKernel.TenantDirectorySnapshot{Tenants: both.Tenants}, nil, false, nil},
		{"bootstrap ID changed", bootstrap("n1e2w3x4"), nil, false, nil},
		{"bootstrap ID matches", bootstrap("a1b2c3d4"), nil, true, nil},
		{"active", both, nil, true, []string{"beta", "zeta"}},
		{"stale response with error", empty, status.Error(codes.Unavailable, "stale"), false, nil},
		{"disconnect", &protoKernel.TenantDirectorySnapshot{}, nil, false, nil},
		{"denied after success", nil, status.Error(codes.PermissionDenied, "refused"), false, nil},
		{"missing method after success", nil, status.Error(codes.Unimplemented, "not supported"), false, nil},
		{"recovered", both, nil, true, []string{"beta", "zeta"}},
		{"removed one", &protoKernel.TenantDirectorySnapshot{Ready: true, Tenants: []*protoKernel.TenantDirectoryEntry{zeta}}, nil, true, []string{"zeta"}},
		{"empty", empty, nil, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, failure = tc.snapshot, tc.err
			sc, err := provider(0)
			if err != nil {
				t.Fatal(err)
			}
			prune, upgrade := reconciler.RecordsGates(true, sc)
			if calls != index+1 || prune || upgrade != tc.ready || sc.TenantsComplete != tc.ready || !slices.Equal(sc.Tenants, tc.names) {
				t.Fatalf("read %d: prune=%v upgrade=%v complete=%v names=%v", calls, prune, upgrade, sc.TenantsComplete, sc.Tenants)
			}
			for _, name := range tc.names {
				if sc.TenantIds[name] != map[string]string{"beta": beta.Tid, "zeta": zeta.Tid}[name] {
					t.Fatal("wrong tenant ID")
				}
			}
			if !slices.ContainsFunc(sc.Kernel.GetTenants(), func(row *protoKernel.BootstrapTenant) bool {
				return row.GetName() == "acme" && row.GetTid() == "a1b2c3d4"
			}) {
				t.Fatal("lost bootstrap tenant")
			}
		})
	}
}

func TestLegacyRecordsSkipConfiguredTenant(t *testing.T) {
	dir := writeDeploymentFixture(t, deploymentFixtureConfig())
	provider := NewServiceConfigProvider(dir, func() (*protoKernel.ConfigState, bool, error) {
		return &protoKernel.ConfigState{Tenants: []*protoKernel.Tenant{
			{Name: "acme", Tid: "n1e2w3x4", Status: protoKernel.TenantStatus_TENANT_STATUS_ACTIVE},
		}}, true, nil
	})
	sc, err := provider(0)
	if err != nil {
		t.Fatal(err)
	}
	if !sc.TenantsComplete || sc.RefusedTenants != nil || len(sc.Tenants) != 0 {
		t.Fatal("legacy records no longer skip an already configured tenant")
	}
}
