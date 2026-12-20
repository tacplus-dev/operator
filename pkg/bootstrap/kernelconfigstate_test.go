package bootstrap

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/tacplus-dev/operator/tacplus/s2sm/state/services/tenant_directory_state"
	grpcconfig_pb "github.com/tacplus-dev/operator/tacplus/types/sys/grpcconfig"
)

// Before the operator's kernel identity is up there is no ConfigState to read:
// the provider renders exactly what operator.yaml lists, as it did before the
// operator read kernel's records.
func TestKernelConfigStateBeforeKernelYieldsNoRecordTenants(t *testing.T) {
	k := &kernelConfigState{}
	if got, read, err := k.Records(); got != nil || read || err != nil {
		t.Fatalf("Records() before the state client exists = %v, want nil", got)
	}
	sc, err := newServiceConfigProvider(recordTenantsTestDir(t), k.Records, true)(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.Tenants) != 0 || sc.RefusedTenants != nil {
		t.Fatalf("Tenants = %v, RefusedTenants = %v; want none", sc.Tenants, sc.RefusedTenants)
	}
}

// On a fresh cluster kernel does not exist until the reconciler deploys it, so
// starting the kernel read must return at once and leave the ServiceManager
// bring-up retrying in the background.
func TestStartKernelConfigStateDoesNotBlockOnKernel(t *testing.T) {
	dir := recordTenantsTestDir(t)
	bootstrapPath := filepath.Join(t.TempDir(), "tacplus", "bootstrap.yaml")

	started := make(chan *kernelConfigState)
	go func() { started <- startKernelConfigState(dir, bootstrapPath, zap.NewNop()) }()
	var k *kernelConfigState
	select {
	case k = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("startKernelConfigState blocked")
	}

	// The bootstrap config is written first; once it is, the background
	// goroutine is in sm.New(), which cannot reach a kernel here.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(bootstrapPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("operator bootstrap config was never written")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got, read, err := k.Records(); got != nil || read || err != nil {
		t.Fatalf("Records() with no kernel reachable = %v, want nil", got)
	}
}

// tacplus 2.8's chassis finds its bootstrap config only at -c/--config or the
// fixed grpcconfig_pb.BootstrapConfigPath, no longer through an environment
// variable (tacplus#262), so the operator writes its own where sm.New() reads
// it. The file holds no key material but is the operator's identity's
// bootstrap: 0600.
func TestWriteOperatorBootstrapConfigAtTheChassisPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tacplus", "bootstrap.yaml")
	if err := writeOperatorBootstrapConfig(recordTenantsTestDir(t), path); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Errorf("%s mode = %v, want 0600", path, fi.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grpcconfig_pb.ConfigFromBytes(data); err != nil {
		t.Errorf("the written bootstrap is not a grpcconfig.Config: %v", err)
	}
	if grpcconfig_pb.BootstrapConfigPath != "/etc/tacplus/bootstrap.yaml" {
		t.Errorf("BootstrapConfigPath = %q: the operator chart mounts /etc/tacplus for it", grpcconfig_pb.BootstrapConfigPath)
	}
}

// A kernel that is down for longer than one bring-up waits must not leave the
// operator without its records until a restart: a failed bring-up is tried
// again until one succeeds, and its state client is then the one read.
func TestKernelConfigStateRetriesTheBringUpUntilItSucceeds(t *testing.T) {
	var attempts atomic.Int32
	want := stoppedDirectoryClient(t)
	k := retryKernelConfigState(func() (*tenant_directory_state.StateClient, error) {
		if attempts.Add(1) < 3 {
			return nil, errors.New("kernel unreachable")
		}
		return want, nil
	}, time.Millisecond, zap.NewNop())

	deadline := time.Now().Add(10 * time.Second)
	for k.client.Load() == nil {
		if time.Now().After(deadline) {
			t.Fatalf("no state client after %d bring-up attempts", attempts.Load())
		}
		time.Sleep(time.Millisecond)
	}
	if got := k.client.Load(); got != want {
		t.Errorf("state client = %p, want the successful bring-up's %p", got, want)
	}
	if got := attempts.Load(); got != 3 {
		t.Errorf("bring-up attempts = %d, want 3: two failures, then the success", got)
	}
}
