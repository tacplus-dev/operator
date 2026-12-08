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
	"github.com/tacplus-dev/operator/tacplus/s2sm/state/services/config_state"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
)

// kernelConfigState is the operator's read of kernel's tenant records: the
// generated kernel.ConfigState state client (operator.proto's state import),
// once the operator's own kernel identity is up. Until then Proto returns nil,
// which recordTenants reads as no record tenants.
type kernelConfigState struct {
	client atomic.Pointer[config_state.StateClient]
	// source, when set, is read instead of client: a test's fake kernel.
	source kernelRecordsSource
}

// kernelRecordsSource is what kernelConfigState reads kernel's records
// through: the generated state client's snapshot, and its stub for the probe.
type kernelRecordsSource interface {
	Proto() *protoKernel.ConfigState
	StateStub() protoKernel.ConfigStateServiceClient
}

func (k *kernelConfigState) records() kernelRecordsSource {
	if k.source != nil {
		return k.source
	}
	if c := k.client.Load(); c != nil {
		return c
	}
	return nil
}

// Proto is the records source NewServiceConfigProvider reads each pass.
func (k *kernelConfigState) Proto() *protoKernel.ConfigState {
	src := k.records()
	if src == nil {
		return nil
	}
	return src.Proto()
}

// kernelRefusalProbeTimeout bounds the one read the probe makes: a kernel
// that does not answer in time is not a refusal.
var kernelRefusalProbeTimeout = 5 * time.Second

// Records is Proto, and, when the snapshot holds no tenant, whether kernel
// refuses this operator the read altogether.
//
// The generated state client retries a refused watch forever and keeps no
// error for it (the refusal arrives on the stream's first Recv, which it
// records as "stream ended"), so an empty snapshot alone cannot tell a kernel
// that has not answered yet from one whose contract does not name the
// operator as an importer of kernel.ConfigState. One short read of the same
// collection through the same stub tells them apart: kernel checks it as the
// same READ on kernel.ConfigState.tenants as the watch. Only PermissionDenied
// is a refusal; any other answer (Unavailable, DeadlineExceeded, success)
// leaves the read pending as before. It is asked again every pass the
// snapshot is empty, so a kernel upgraded to one that authorizes the read
// clears the refusal by itself.
func (k *kernelConfigState) Records() (*protoKernel.ConfigState, error) {
	src := k.records()
	if src == nil {
		return nil, nil
	}
	state := src.Proto()
	if len(state.GetTenants()) > 0 {
		return state, nil
	}
	return state, probeKernelRefusal(src.StateStub())
}

// probeKernelRefusal reads the size of kernel's tenants collection and
// returns an error only when kernel refuses that read (PermissionDenied).
func probeKernelRefusal(stub protoKernel.ConfigStateServiceClient) error {
	// trace: unrelated: the probe is the reconcile loop's own, made on a
	// timer; no inbound request causes it.
	ctx, cancel := context.WithTimeout(context.Background(), kernelRefusalProbeTimeout)
	defer cancel()
	_, err := stub.SizeTenants(ctx, &protoKernel.TenantsSizeRequest{})
	if status.Code(err) != codes.PermissionDenied {
		return nil
	}
	return fmt.Errorf("kernel refuses this operator's read of its tenant records "+
		"(PermissionDenied: the kernel's contract does not name the operator as an importer of kernel.ConfigState): %w", err)
}

// kernelIdentityRetryInterval is how long the operator waits after a failed
// bring-up of its kernel identity before it tries again.
const kernelIdentityRetryInterval = 30 * time.Second

// startKernelConfigState brings up the operator's own ServiceManager and hands
// its ConfigState state client to the returned kernelConfigState.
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
	return retryKernelConfigState(func() (*config_state.StateClient, error) {
		return kernelStateClient(cfgDir, bootstrapPath)
	}, kernelIdentityRetryInterval, log)
}

// retryKernelConfigState calls bringUp in the background until it succeeds,
// waiting every between attempts, and hands its state client to the returned
// kernelConfigState.
func retryKernelConfigState(bringUp func() (*config_state.StateClient, error), every time.Duration, log *zap.Logger) *kernelConfigState {
	k := &kernelConfigState{}
	go func() {
		for attempt := 1; ; attempt++ {
			c, err := bringUp()
			if err == nil {
				k.client.Store(c)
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
// ServiceManager, returning the kernel.ConfigState state client.
//
// sm.New() is the same bootstrap opa uses. SetServing(true)
// follows it because New() leaves the health handle NOT_SERVING and only Run()
// flips it — and the operator does not call Run(): it serves no gRPC of its own
// here, it only needs the kernel identity and the state client that come with it.
func kernelStateClient(cfgDir, bootstrapPath string) (*config_state.StateClient, error) {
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
	return s.StateClients().Services().ConfigState(), nil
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
