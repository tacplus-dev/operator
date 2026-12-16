package bootstrap

import (
	"context"
	"testing"
	"time"

	"github.com/tacplus-dev/operator/pkg/reconciler"
	"github.com/tacplus-dev/operator/tacplus/chassis/servicemanager"
	"github.com/tacplus-dev/operator/tacplus/s2sm/state/services/tenant_directory_state"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func stoppedDirectoryClient(t *testing.T) *tenant_directory_state.StateClient {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c, err := tenant_directory_state.NewStateClient(ctx, &servicemanager.ServiceManager{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestDirectoryWatchTriggersFreshReads(t *testing.T) {
	client := stoppedDirectoryClient(t)
	k := retryKernelConfigState(func() (*tenant_directory_state.StateClient, error) { return client, nil }, time.Millisecond, zap.NewNop())
	var next *protoKernel.TenantDirectorySnapshot
	var failure error
	k.fetch = func(context.Context) (*protoKernel.TenantDirectorySnapshot, error) { return next, failure }
	provider := newServiceConfigProvider(writeDeploymentFixture(t, deploymentFixtureConfig()), k.Records, true)
	check := func(ready bool, count int) {
		t.Helper()
		select {
		case <-k.changed:
		case <-time.After(3 * time.Second):
			t.Fatal("no reconcile requested")
		}
		if k.client.Load() != client {
			t.Fatal("startup notified before client installed")
		}
		sc, err := provider(0)
		if err != nil {
			t.Fatal(err)
		}
		prune, upgrade := reconciler.RecordsGates(true, sc)
		if prune || upgrade != ready || sc.TenantsComplete != ready || len(sc.Tenants) != count {
			t.Fatalf("prune=%v, upgrade=%v, complete=%v, records=%d", prune, upgrade, sc.TenantsComplete, len(sc.Tenants))
		}
	}
	// The generated client may have delivered its first update before Subscribe.
	active := &protoKernel.TenantDirectorySnapshot{Ready: true, Tenants: []*protoKernel.TenantDirectoryEntry{{Name: "beta", Tid: "b1y2x3w4", Status: protoKernel.TenantStatus_TENANT_STATUS_ACTIVE}}}
	next = active
	check(true, 1)
	// Changes received during a reconcile coalesce. A failed confirmation
	// must not apply the last cached value.
	failure = status.Error(codes.Unavailable, "stream interrupted")
	for range 10 {
		k.OnDirectoryChange(active)
	}
	check(false, 0)
	if len(k.changed) != 0 {
		t.Fatal("duplicate wakeups")
	}
	failure = nil
	next = &protoKernel.TenantDirectorySnapshot{}
	k.OnDirectoryChange(active)
	check(false, 0)
	next = &protoKernel.TenantDirectorySnapshot{Ready: true}
	k.OnDirectoryChange(active)
	check(true, 0)
	next = active
	k.OnDirectoryChange(next)
	check(true, 1)
}
