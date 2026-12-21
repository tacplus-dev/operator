package bootstrap

import (
	"context"
	"fmt"
	"strings"
	"testing"

	dpv1 "github.com/tacplus-dev/deploymentproxy/api/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/tacplus-dev/operator/pkg/deployment"
	"github.com/tacplus-dev/operator/pkg/reconciler"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
)

// pruneTestManager is the part of a controller-runtime manager reconciler.New
// reads: the fake API server, as both its client and its API reader.
type pruneTestManager struct {
	manager.Manager
	c client.Client
}

func (m pruneTestManager) GetClient() client.Client       { return m.c }
func (m pruneTestManager) GetAPIReader() client.Reader    { return m.c }
func (m pruneTestManager) GetConfig() *rest.Config        { return &rest.Config{} }
func (m pruneTestManager) GetRESTMapper() meta.RESTMapper { return nil }

// pruneTestCluster is a fake API server holding a Ready TenantNamespace for
// every tenant cfg gives one and for zeta, a tenant kernel's records held
// on an earlier pass.
func pruneTestCluster(t *testing.T, tids map[string]string) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := dpv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var objs []client.Object
	for tenant, tid := range tids {
		objs = append(objs, &dpv1.TenantNamespace{
			ObjectMeta: metav1.ObjectMeta{Name: tid, Namespace: "tac-prod", Annotations: map[string]string{"tacplus.dev/tenant": tenant}},
			Spec:       dpv1.TenantNamespaceSpec{Tid: tid},
			Status: dpv1.TenantNamespaceStatus{Namespace: deployment.TenantNamespace("prod", tid), Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready", LastTransitionTime: metav1.Now()}}},
		})
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

// A pass whose read of kernel's records did not happen, failed or is
// incomplete deletes no tenant namespace and upgrades no running release:
// zeta's namespace, and with it its data, survives every such pass. The read
// goes through the real producer (kernelConfigState.Records, its fetch
// standing in for the generated Directory().Fetch), the real providers and
// the reconciler's real tenant namespace step. Both providers are driven: the
// directory's active-only one the operator runs, which never prunes and whose
// exposure is the upgrade (tenantsRead), and NewServiceConfigProvider's, which
// may prune: only a confirmed snapshot without zeta deletes zeta's namespace.
func TestUnreadRecordsPruneNoTenantNamespace(t *testing.T) {
	cfg := deploymentFixtureConfig()
	dir := writeDeploymentFixture(t, cfg)
	active := protoKernel.TenantStatus_TENANT_STATUS_ACTIVE
	zeta := &protoKernel.TenantDirectoryEntry{Name: "zeta", Tid: "z1y2x3w4", Status: active}
	beta := &protoKernel.TenantDirectoryEntry{Name: "beta", Tid: "b1y2x3w4", Status: active}
	for _, tc := range []struct {
		name     string
		noClient bool
		snapshot *protoKernel.TenantDirectorySnapshot
		err      error
		seen     bool
		read     bool // a confirmed snapshot
		zeta     bool // that holds zeta
	}{
		{name: "no state client yet", noClient: true},
		{name: "fetch unavailable", err: status.Error(codes.Unavailable, "offline")},
		{name: "fetch timed out", err: context.DeadlineExceeded},
		{name: "empty snapshot not ready", snapshot: &protoKernel.TenantDirectorySnapshot{}},
		{name: "partial snapshot not ready", snapshot: &protoKernel.TenantDirectorySnapshot{Tenants: []*protoKernel.TenantDirectoryEntry{beta}}},
		{name: "empty snapshot with an error", snapshot: &protoKernel.TenantDirectorySnapshot{Ready: true}, err: status.Error(codes.Unavailable, "stale")},
		{name: "denied after a read", err: status.Error(codes.PermissionDenied, "refused"), seen: true},
		{name: "denied before any read", err: status.Error(codes.PermissionDenied, "refused")},
		{name: "ready with zeta", snapshot: &protoKernel.TenantDirectorySnapshot{Ready: true, Tenants: []*protoKernel.TenantDirectoryEntry{zeta}}, read: true, zeta: true},
		{name: "ready and empty", snapshot: &protoKernel.TenantDirectorySnapshot{Ready: true}, read: true},
	} {
		for _, activeOnly := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/activeOnly=%v", tc.name, activeOnly), func(t *testing.T) {
				k := &kernelConfigState{}
				if !tc.noClient {
					k.fetch = func(context.Context) (*protoKernel.TenantDirectorySnapshot, error) { return tc.snapshot, tc.err }
				}
				k.seen.Store(tc.seen)
				provider := newServiceConfigProvider(dir, k.Records, activeOnly)
				sc, err := provider(0)
				if err != nil {
					t.Fatal(err)
				}
				tids := deployment.TenantTids(cfg)
				tids["zeta"] = zeta.Tid
				cl := pruneTestCluster(t, tids)
				r := reconciler.New(cfg, provider, nil, pruneTestManager{c: cl}, zap.NewNop(), "tac-prod", "3", "3.0", nil, nil)
				tenantsRead, err := r.SyncTenantNamespaces(t.Context(), sc)
				if err != nil {
					t.Fatal(err)
				}
				// The active-only provider never prunes, so an absent zeta stays and
				// blocks the upgrade; the other prunes it on a read, which covers it.
				wantPruned := !activeOnly && tc.read && !tc.zeta
				wantRead := tc.read && (tc.zeta || !activeOnly)
				var tn dpv1.TenantNamespace
				err = cl.Get(t.Context(), client.ObjectKey{Namespace: "tac-prod", Name: zeta.Tid}, &tn)
				if gone := err != nil; gone != wantPruned || tenantsRead != wantRead {
					t.Fatalf("zeta's TenantNamespace deleted = %v (%v), tenantsRead = %v; want %v, %v (TenantsComplete = %v)",
						gone, err, tenantsRead, wantPruned, wantRead, sc.TenantsComplete)
				}
			})
		}
	}
}

// Kernel records that still hold the built-in people tenant of a kernel
// before 3.0 are refused outright: the pass renders nothing and so prunes
// nothing, rather than taking the old tenant for one to delete.
func TestRecordsHoldingTheRetiredPeopleTenantAreRefused(t *testing.T) {
	dir := writeDeploymentFixture(t, deploymentFixtureConfig())
	for name, tenant := range map[string]*protoKernel.TenantDirectoryEntry{
		"by tid":  {Name: "people", Tid: "00000001", Status: protoKernel.TenantStatus_TENANT_STATUS_ACTIVE},
		"renamed": {Name: "folk", Tid: "00000001", Status: protoKernel.TenantStatus_TENANT_STATUS_SUSPENDED},
	} {
		t.Run(name, func(t *testing.T) {
			k := &kernelConfigState{fetch: func(context.Context) (*protoKernel.TenantDirectorySnapshot, error) {
				return &protoKernel.TenantDirectorySnapshot{Ready: true, Tenants: []*protoKernel.TenantDirectoryEntry{tenant}}, nil
			}}
			for _, provider := range []reconciler.ServiceConfigProvider{newServiceConfigProvider(dir, k.Records, true), NewServiceConfigProvider(dir, k.Records)} {
				sc, err := provider(0)
				if err == nil || sc != nil || !strings.Contains(err.Error(), "tid 00000001") || !strings.Contains(err.Error(), "deploy 3.0 fresh") {
					t.Fatalf("records holding the retired people tenant: sc = %v, err = %v", sc, err)
				}
			}
		})
	}
	// Records are matched by the retired tid alone: a 3.0 tenant named people,
	// with a tid of its own or (pending) none yet, is not the retired one.
	for _, tid := range []string{"peop0001", ""} {
		k := &kernelConfigState{fetch: func(context.Context) (*protoKernel.TenantDirectorySnapshot, error) {
			return &protoKernel.TenantDirectorySnapshot{Ready: true, Tenants: []*protoKernel.TenantDirectoryEntry{
				{Name: "people", Tid: tid, Status: protoKernel.TenantStatus_TENANT_STATUS_ACTIVE}}}, nil
		}}
		if _, err := NewServiceConfigProvider(dir, k.Records)(0); err != nil {
			t.Fatalf("a people record with tid %q was refused: %v", tid, err)
		}
	}
}
