package bootstrap

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tacplus-dev/operator/pkg/reconciler"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
)

type fakeKernelState struct {
	snapshot *protoKernel.TenantDirectorySnapshot
	err      error
	hang     bool
}

func (f *fakeKernelState) answer(err error) { f.err = err }

func newFakeKernel(t *testing.T) (*fakeKernelState, *kernelConfigState) {
	t.Helper()
	fake := &fakeKernelState{}
	return fake, &kernelConfigState{fetch: func(ctx context.Context) (*protoKernel.TenantDirectorySnapshot, error) {
		if fake.hang {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return fake.snapshot, fake.err
	}}
}

func refusalTestPass(t *testing.T, dir string, k *kernelConfigState) *reconciler.ServiceConfigs {
	t.Helper()
	sc, err := newServiceConfigProvider(dir, k.Records, true)(0)
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

// A kernel whose contract does not name the operator as an importer of
// kernel.TenantDirectoryState answers its read with PermissionDenied, for good: no
// record tenant can exist that this operator approved, so the pass renders
// operator.yaml's tenants alone and may upgrade a running release. A refusal
// is not a read, so it deletes no tenant namespace.
func TestProviderAppliesWhenKernelRefusesTheRecords(t *testing.T) {
	dir := recordTenantsTestDir(t)
	fake, k := newFakeKernel(t)
	fake.answer(status.Error(codes.PermissionDenied, `service "operator" is not authorized for READ on "kernel.TenantDirectoryState.directory"`))

	sc := refusalTestPass(t, dir, k)
	if sc.RecordsRefused == nil || !strings.Contains(sc.RecordsRefused.Error(), "PermissionDenied") {
		t.Fatalf("RecordsRefused = %v, want the kernel's PermissionDenied", sc.RecordsRefused)
	}
	if len(sc.Tenants) != 0 || len(sc.TenantIds) != 0 || sc.TenantsComplete {
		t.Errorf("Tenants = %v, TenantIds = %v, TenantsComplete = %v; want none, none, false", sc.Tenants, sc.TenantIds, sc.TenantsComplete)
	}
	if prune, tenantsRead := reconciler.RecordsGates(true, sc); prune || !tenantsRead {
		t.Errorf("gates on a refusal: prune = %v, tenantsRead = %v; want false, true", prune, tenantsRead)
	}
}

// Every other failure leaves the read pending, as before: the release is left
// unchanged and no namespace is deleted.
func TestProviderWaitsWhenKernelDoesNotRefuse(t *testing.T) {
	defer func(d time.Duration) { kernelRefusalProbeTimeout = d }(kernelRefusalProbeTimeout)
	kernelRefusalProbeTimeout = 200 * time.Millisecond

	for _, tc := range []struct {
		name string
		set  func(*fakeKernelState)
	}{
		{"unavailable", func(f *fakeKernelState) { f.answer(status.Error(codes.Unavailable, "kernel down")) }},
		{"unauthenticated", func(f *fakeKernelState) { f.answer(status.Error(codes.Unauthenticated, "token expired")) }},
		{"no answer", func(f *fakeKernelState) { f.hang = true }},
		{"healthy, empty snapshot", func(f *fakeKernelState) { f.answer(nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := recordTenantsTestDir(t)
			fake, k := newFakeKernel(t)
			tc.set(fake)
			sc := refusalTestPass(t, dir, k)
			if sc.RecordsRefused != nil || sc.TenantsComplete || len(sc.Tenants) != 0 {
				t.Fatalf("RecordsRefused = %v, TenantsComplete = %v, Tenants = %v; want nil, false, none", sc.RecordsRefused, sc.TenantsComplete, sc.Tenants)
			}
			if prune, tenantsRead := reconciler.RecordsGates(true, sc); prune || tenantsRead {
				t.Errorf("gates: prune = %v, tenantsRead = %v; want false, false", prune, tenantsRead)
			}
		})
	}

	// Before the kernel identity is up there is nothing to probe.
	if state, read, err := (&kernelConfigState{}).Records(); state != nil || read || err != nil {
		t.Errorf("Records() before the state client exists = %v, %v, %v; want nil, false, nil", state, read, err)
	}
}

// A kernel upgraded to one whose contract authorizes the read clears the
// refusal by itself: the next passes read its records, render its tenants and
// leave namespace deletion to a separate authority.
func TestProviderReadsTheRecordsOnceTheRefusalClears(t *testing.T) {
	dir := recordTenantsTestDir(t)
	fake, k := newFakeKernel(t)
	fake.answer(status.Error(codes.PermissionDenied, "not authorized"))
	if sc := refusalTestPass(t, dir, k); sc.RecordsRefused == nil {
		t.Fatal("first pass: no refusal")
	}

	// Authorized, the watch not caught up yet: pending, as before.
	fake.answer(nil)
	sc := refusalTestPass(t, dir, k)
	if sc.RecordsRefused != nil || sc.TenantsComplete {
		t.Fatalf("authorized, empty snapshot: RecordsRefused = %v, TenantsComplete = %v; want nil, false", sc.RecordsRefused, sc.TenantsComplete)
	}

	fake.snapshot = &protoKernel.TenantDirectorySnapshot{Ready: true, Tenants: []*protoKernel.TenantDirectoryEntry{{Name: "thescottsweb-com", Tid: "a1b2c3d4", Status: protoKernel.TenantStatus_TENANT_STATUS_ACTIVE}}}
	sc = refusalTestPass(t, dir, k)
	if sc.RecordsRefused != nil || !sc.TenantsComplete {
		t.Fatalf("records read: RecordsRefused = %v, TenantsComplete = %v; want nil, true", sc.RecordsRefused, sc.TenantsComplete)
	}
	if want := []string{"thescottsweb-com"}; strings.Join(sc.Tenants, ",") != strings.Join(want, ",") {
		t.Errorf("Tenants = %v, want %v", sc.Tenants, want)
	}
	if prune, tenantsRead := reconciler.RecordsGates(true, sc); prune || !tenantsRead {
		t.Errorf("gates once read: prune = %v, tenantsRead = %v; want false, true", prune, tenantsRead)
	}
}
