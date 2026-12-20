package bootstrap

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	sm "github.com/tacplus-dev/operator/tacplus/s2sm"
	"github.com/tacplus-dev/operator/tacplus/s2sm/state/services/tenant_directory_state"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
)

// The operator reads a narrow directory through the generated state client.
// A cache hit alone does not establish current membership.
type kernelConfigState struct {
	changed chan struct{}
	client  atomic.Pointer[tenant_directory_state.StateClient]
	// Once a directory has been read, losing access cannot justify replacing
	// a running release with the bootstrap tenants alone.
	seen atomic.Bool
	// fetch substitutes the generated Directory().Fetch in tests.
	fetch func(context.Context) (*protoKernel.TenantDirectorySnapshot, error)
}

var kernelRefusalProbeTimeout = 5 * time.Second

// Records reads kernel's tenant directory. read is true only for a snapshot
// kernel confirms complete (Ready), and only then is state the directory: it
// may hold no tenant at all (none is built in, kernel#142). Every other
// outcome (no state client yet, a failed or timed-out fetch, a snapshot not
// Ready) is read false, never an empty state, so no caller can take a read
// that did not happen for a directory that holds nothing. Only the three
// public fields are adapted for the existing chart renderer.
func (k *kernelConfigState) Records() (state *protoKernel.ConfigState, read bool, err error) {
	fetch := k.fetch
	if fetch == nil {
		c := k.client.Load()
		if c == nil {
			return nil, false, nil
		}
		fetch = c.Directory().Fetch
	}
	// trace: unrelated: this read belongs to the reconcile timer.
	ctx, cancel := context.WithTimeout(context.Background(), kernelRefusalProbeTimeout)
	defer cancel()
	directory, err := fetch(ctx)
	if err != nil {
		switch status.Code(err) {
		case codes.PermissionDenied, codes.Unimplemented:
			if k.seen.Load() {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("kernel refuses this operator's tenant directory read: %w", err)
		}
		return nil, false, nil
	}
	if !directory.GetReady() {
		return nil, false, nil
	}
	k.seen.Store(true)
	state = &protoKernel.ConfigState{}
	for _, entry := range directory.GetTenants() {
		state.Tenants = append(state.Tenants, &protoKernel.Tenant{Name: entry.GetName(), Tid: entry.GetTid(), Status: entry.GetStatus()})
	}
	return state, true, nil
}

// OnDirectoryChange wakes the single reconcile loop. One pending wakeup
// covers a burst of updates because Records fetches the current snapshot.
func (k *kernelConfigState) OnDirectoryChange(_ *protoKernel.TenantDirectorySnapshot) {
	select {
	case k.changed <- struct{}{}:
	default:
	}
}

// kernelIdentityRetryInterval is how long the operator waits after a failed
// bring-up of its kernel identity before it tries again.
const kernelIdentityRetryInterval = 30 * time.Second

// startKernelConfigState brings up the operator's own ServiceManager and hands
// its directory client to the returned kernelConfigState.
//
// It runs in the background, and it must. sm.New() blocks until the operator
// can authenticate to kernel, retrying for many minutes before giving up — and
// on a fresh cluster kernel does not exist until this very reconciler has
// deployed it. Bootstrapping synchronously would deadlock the first install.
// Until it succeeds the reconciler renders operator.yaml's tenants only, and
// leaves a running release unchanged (reconciler.applyRelease).
//
// A bring-up that fails is tried again, for as long as the operator runs: a
// kernel that is down for longer than sm.New() waits must not leave the
// operator unable to read its records, and so to upgrade its release, until a
// restart.
//
// bootstrapPath is where sm.New() reads the bootstrap config:
// grpcconfig_pb.BootstrapConfigPath in the operator, a temp path in tests.
func startKernelConfigState(cfgDir, bootstrapPath string, log *zap.Logger) *kernelConfigState {
	return retryKernelConfigState(func() (*tenant_directory_state.StateClient, error) {
		return kernelStateClient(cfgDir, bootstrapPath)
	}, kernelIdentityRetryInterval, log)
}

// retryKernelConfigState calls bringUp in the background until it succeeds,
// waiting every between attempts, and hands its state client to the returned
// kernelConfigState.
func retryKernelConfigState(bringUp func() (*tenant_directory_state.StateClient, error), every time.Duration, log *zap.Logger) *kernelConfigState {
	k := &kernelConfigState{changed: make(chan struct{}, 1)}
	go func() {
		for attempt := 1; ; attempt++ {
			c, err := bringUp()
			if err == nil {
				k.client.Store(c)
				c.Directory().Subscribe(k)
				// The generated watch starts before Subscribe and does not replay.
				k.OnDirectoryChange(nil)
				log.Info("operator kernel identity established; reading kernel tenant records", zap.Int("attempt", attempt))
				return
			}
			log.Warn("operator kernel identity unavailable: kernel tenant records are not deployed, and a running release is left unchanged, until it is up; retrying",
				zap.Error(err), zap.Int("attempt", attempt), zap.Duration("retry_in", every))
			time.Sleep(every)
		}
	}()
	return k
}

// kernelStateClient writes the operator's bootstrap config and brings up its
// ServiceManager, returning the kernel.TenantDirectoryState client.
//
// sm.New() is the same bootstrap opa uses. SetServing(true)
// follows it because New() leaves the health handle NOT_SERVING and only Run()
// flips it — and the operator does not call Run(): it serves no gRPC of its own
// here, it only needs the kernel identity and the state client that come with it.
func kernelStateClient(cfgDir, bootstrapPath string) (*tenant_directory_state.StateClient, error) {
	// Written on every attempt: the config directory it is built from may
	// have changed since the last one.
	if err := writeOperatorBootstrapConfig(cfgDir, bootstrapPath); err != nil {
		return nil, fmt.Errorf("writing bootstrap config: %w", err)
	}
	s, err := sm.New()
	if err != nil {
		return nil, err
	}
	s.SetServing(true)
	return s.StateClients().Services().TenantDirectoryState(), nil
}

// writeOperatorBootstrapConfig generates the operator's own chassis bootstrap
// config and writes it at path. grpcconfig.LoadConfig (and therefore sm.New)
// reads it from the fixed grpcconfig_pb.BootstrapConfigPath: since tacplus 2.8
// no environment variable moves it (tacplus#262), so the operator writes it
// there, on the emptyDir its chart mounts at /etc/tacplus (#75).
//
// The operator generates this for itself because nothing else can: it is the
// component that generates every other service's bootstrap config, from the
// PKI and topology in its own config directory. The file is written outside
// cfgDir so it is never picked up by the config bundle; it holds trusted CAs
// and endpoints only, no key material.
func writeOperatorBootstrapConfig(cfgDir, path string) error {
	dc, err := BuildDeployConfigs(cfgDir)
	if err != nil {
		return fmt.Errorf("building deploy configs: %w", err)
	}
	if len(dc.OperatorBootstrapConfig) == 0 {
		return fmt.Errorf("no operator bootstrap config was generated")
	}

	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, dc.OperatorBootstrapConfig, 0600); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}
