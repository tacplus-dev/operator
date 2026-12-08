package bootstrap

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/tacplus-dev/operator/pkg/reconciler"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
)

// fakeKernelState is an in-process kernel.ConfigState state service: it
// answers the probe's read of the tenants collection with sizeErr (nil: an
// empty collection), or, when hang is set, not at all.
type fakeKernelState struct {
	protoKernel.UnimplementedConfigStateServiceServer
	sizeErr atomic.Pointer[error]
	hang    atomic.Bool
}

func (f *fakeKernelState) SizeTenants(ctx context.Context, _ *protoKernel.TenantsSizeRequest) (*protoKernel.TenantsSizeResponse, error) {
	if f.hang.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err := f.sizeErr.Load(); err != nil && *err != nil {
		return nil, *err
	}
	return &protoKernel.TenantsSizeResponse{}, nil
}

func (f *fakeKernelState) answer(err error) { f.sizeErr.Store(&err) }

// fakeKernelSource is the generated state client as kernelConfigState reads
// it: a snapshot, and the stub of the fake kernel above.
type fakeKernelSource struct {
	snapshot atomic.Pointer[protoKernel.ConfigState]
	stub     protoKernel.ConfigStateServiceClient
}

func (s *fakeKernelSource) Proto() *protoKernel.ConfigState {
	if st := s.snapshot.Load(); st != nil {
		return st
	}
	return &protoKernel.ConfigState{}
}

func (s *fakeKernelSource) StateStub() protoKernel.ConfigStateServiceClient { return s.stub }

// newFakeKernel serves a fakeKernelState over an in-process gRPC connection
// and returns it with a kernelConfigState that reads it.
func newFakeKernel(t *testing.T) (*fakeKernelState, *fakeKernelSource, *kernelConfigState) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	fake := &fakeKernelState{}
	protoKernel.RegisterConfigStateServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///fake-kernel",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	src := &fakeKernelSource{stub: protoKernel.NewConfigStateServiceClient(conn)}
	return fake, src, &kernelConfigState{source: src}
}

func refusalTestPass(t *testing.T, dir string, k *kernelConfigState) *reconciler.ServiceConfigs {
	t.Helper()
	sc, err := newServiceConfigProvider(dir, k.Records)(0)
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

// A kernel whose contract does not name the operator as an importer of
// kernel.ConfigState answers its read with PermissionDenied, for good: no
// record tenant can exist that this operator approved, so the pass renders
// operator.yaml's tenants alone and may upgrade a running release. A refusal
// is not a read, so it deletes no tenant namespace.
func TestProviderAppliesWhenKernelRefusesTheRecords(t *testing.T) {
	dir := recordTenantsTestDir(t)
	fake, _, k := newFakeKernel(t)
	fake.answer(status.Error(codes.PermissionDenied, `service "operator" is not authorized for READ on "kernel.ConfigState.tenants"`))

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
		{"no answer", func(f *fakeKernelState) { f.hang.Store(true) }},
		{"healthy, empty snapshot", func(f *fakeKernelState) { f.answer(nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := recordTenantsTestDir(t)
			fake, _, k := newFakeKernel(t)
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
	if state, err := (&kernelConfigState{}).Records(); state != nil || err != nil {
		t.Errorf("Records() before the state client exists = %v, %v; want nil, nil", state, err)
	}
}

// A kernel upgraded to one whose contract authorizes the read clears the
// refusal by itself: the next passes read its records, render its tenants and
// may delete a namespace no tenant names.
func TestProviderReadsTheRecordsOnceTheRefusalClears(t *testing.T) {
	dir := recordTenantsTestDir(t)
	fake, src, k := newFakeKernel(t)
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

	src.snapshot.Store(recordTenantsTestState())
	sc = refusalTestPass(t, dir, k)
	if sc.RecordsRefused != nil || !sc.TenantsComplete {
		t.Fatalf("records read: RecordsRefused = %v, TenantsComplete = %v; want nil, true", sc.RecordsRefused, sc.TenantsComplete)
	}
	if want := []string{"thescottsweb-com"}; strings.Join(sc.Tenants, ",") != strings.Join(want, ",") {
		t.Errorf("Tenants = %v, want %v", sc.Tenants, want)
	}
	if prune, tenantsRead := reconciler.RecordsGates(true, sc); !prune || !tenantsRead {
		t.Errorf("gates once read: prune = %v, tenantsRead = %v; want true, true", prune, tenantsRead)
	}
}
