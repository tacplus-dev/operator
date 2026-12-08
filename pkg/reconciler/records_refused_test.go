package reconciler

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"helm.sh/helm/v3/pkg/chartutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// What one pass's read of kernel's tenant records allows: only a read may
// delete a tenant namespace; a read, or a kernel that refuses the read, may
// upgrade a running release; anything else leaves both alone.
func TestRecordsGates(t *testing.T) {
	refused := errors.New("PermissionDenied")
	for _, tc := range []struct {
		name            string
		hasProvider     bool
		sc              *ServiceConfigs
		prune, upgrades bool
	}{
		{"no provider", false, nil, true, true},
		{"provider without overrides", true, nil, false, true},
		{"records not read yet", true, &ServiceConfigs{}, false, false},
		{"records read", true, &ServiceConfigs{TenantsComplete: true}, true, true},
		{"kernel refuses the read", true, &ServiceConfigs{RecordsRefused: refused}, false, true},
	} {
		prune, tenantsRead := RecordsGates(tc.hasProvider, tc.sc)
		if prune != tc.prune || tenantsRead != tc.upgrades {
			t.Errorf("%s: prune = %v, tenantsRead = %v; want %v, %v", tc.name, prune, tenantsRead, tc.prune, tc.upgrades)
		}
	}
}

// A kernel that refuses the operator the read of its records holds no record
// tenant this operator approved: the running release is upgraded to the chart
// of operator.yaml's tenants, where before it was left unchanged for good.
func TestApplyReleaseUpgradesARunningReleaseWhenKernelRefusesTheRecords(t *testing.T) {
	ctx := context.Background()
	cfg := stalePendingReleaseStorage(t)
	cfg.Capabilities = chartutil.DefaultCapabilities
	r := &Reconciler{
		client: fake.NewClientBuilder().WithScheme(immutableTestScheme(t)).Build(),
		log:    zap.NewNop(),
	}
	ch := generatedTestChart(t)
	if err := r.applyRelease(ctx, cfg, ch, "schematic", map[string]interface{}{"kernel0": map[string]interface{}{"config": "seed: one\n"}}, true); err != nil {
		t.Fatal(err)
	}

	_, tenantsRead := RecordsGates(true, &ServiceConfigs{RecordsRefused: errors.New("PermissionDenied")})
	changed := map[string]interface{}{"kernel0": map[string]interface{}{"config": "seed: two\n"}}
	if err := r.applyRelease(ctx, cfg, ch, "schematic", changed, tenantsRead); err != nil {
		t.Fatal(err)
	}
	deployed, err := cfg.Releases.Deployed(releaseName)
	if err != nil {
		t.Fatal(err)
	}
	if deployed.Version != 2 {
		t.Fatalf("with kernel refusing the records the release is at revision %d, want 2", deployed.Version)
	}
}

// The refusal is logged at Warn when it starts and at Info when it ends, once
// each, not every pass.
func TestRecordsRefusedIsLoggedOncePerChange(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	r := &Reconciler{log: zap.New(core)}
	refused := &ServiceConfigs{RecordsRefused: errors.New("PermissionDenied")}

	for _, sc := range []*ServiceConfigs{{}, refused, refused, refused, {TenantsComplete: true}, {TenantsComplete: true}, refused} {
		r.noteRecordsRefused(sc)
	}
	var got []zapcore.Level
	for _, e := range logs.All() {
		got = append(got, e.Level)
	}
	want := []zapcore.Level{zapcore.WarnLevel, zapcore.InfoLevel, zapcore.WarnLevel}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("logged levels %v, want %v (a Warn when it starts, an Info when it ends)", got, want)
	}
}
