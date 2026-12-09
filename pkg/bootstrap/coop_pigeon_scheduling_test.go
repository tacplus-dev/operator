package bootstrap

import (
	"maps"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/tacplus-dev/operator/pkg/helm"
	protoServicesConfig "github.com/tacplus-dev/operator/tacplus/types/generated/services_config"
	protoCoop "github.com/tacplus-dev/operator/tacplus/types/services/coop"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

var (
	archPigeonToleration = &protoCoop.Toleration{
		Key:      "kubernetes.io/arch",
		Operator: protoCoop.TolerationOperator_TOLERATION_OPERATOR_EQUAL,
		Value:    "arm64",
		Effect:   protoCoop.TaintEffect_TAINT_EFFECT_NO_SCHEDULE,
	}
	tenantPoolPigeonToleration = &protoCoop.Toleration{
		Key:      helm.NodePoolLabel,
		Operator: protoCoop.TolerationOperator_TOLERATION_OPERATOR_EQUAL,
		Value:    helm.TenantPool,
		Effect:   protoCoop.TaintEffect_TAINT_EFFECT_NO_SCHEDULE,
	}
)

// sameScheduling reports whether the coop's pigeon_scheduling says what
// helm.TenantScheduling does, toleration by toleration.
func sameScheduling(got *protoCoop.PigeonScheduling, want helm.Scheduling) bool {
	if len(got.GetTolerations()) != len(want.Tolerations) || len(got.GetNodeAffinity()) != 0 {
		return false
	}
	for i, t := range want.Tolerations {
		g := got.GetTolerations()[i]
		if g.GetKey() != t.Key || g.GetValue() != t.Value ||
			g.GetOperator().String() != coopTolerationOperators[t.Operator] ||
			g.GetEffect().String() != coopTaintEffects[t.Effect] {
			return false
		}
	}
	return maps.Equal(got.GetNodeSelector(), want.NodeSelector)
}

// A deployment's chart is rendered without node pools, so its tenant
// workloads carry the arch toleration alone: the coop is told the same for its
// pigeon Jobs (#89; seatrials' pigeons stayed Pending on every node's taint).
func TestCoopConfigSchedulesPigeonsAsTheTenantWorkloads(t *testing.T) {
	RegisterAppServices([]string{"coop"})
	t.Cleanup(func() { RegisterAppServices(nil) })
	dc, err := BuildDeployConfigs(writeCoopDeploymentFixture(t, "max_live_runs: 5\n"))
	if err != nil {
		t.Fatal(err)
	}
	kernel, err := protoKernel.ConfigFromBytes(dc.BootstrapYAMLs[0])
	if err != nil {
		t.Fatal(err)
	}
	coop := kernel.GetConfigs().GetCoopConfig()
	want := &protoCoop.PigeonScheduling{Tolerations: []*protoCoop.Toleration{archPigeonToleration}}
	if got := coop.GetPigeonScheduling(); !proto.Equal(got, want) {
		t.Errorf("coop_config.pigeon_scheduling = %v, want %v", got, want)
	}
	if !sameScheduling(coop.GetPigeonScheduling(), helm.TenantScheduling(false)) {
		t.Errorf("coop_config.pigeon_scheduling = %v, not helm.TenantScheduling(false) = %+v", coop.GetPigeonScheduling(), helm.TenantScheduling(false))
	}
	if coop.GetMaxLiveRuns() != 5 {
		t.Errorf("coop_config.max_live_runs = %d, want coop.yaml's 5 beside the scheduling", coop.GetMaxLiveRuns())
	}
}

// With node pools, a tenant workload tolerates the tenant pool's taint and
// selects that pool; so does a pigeon, by the enum names of the coop's Config.
func TestCoopPigeonSchedulingInPoolMode(t *testing.T) {
	holder := &protoServicesConfig.Services{}
	set, err := setCoopPigeonScheduling(holder, coopDeploymentConfig(), true)
	if err != nil || !set {
		t.Fatalf("setCoopPigeonScheduling() = %v, %v; want true, nil", set, err)
	}
	want := &protoCoop.PigeonScheduling{
		Tolerations:  []*protoCoop.Toleration{archPigeonToleration, tenantPoolPigeonToleration},
		NodeSelector: map[string]string{helm.NodePoolLabel: helm.TenantPool},
	}
	got := holder.GetCoopConfig().GetPigeonScheduling()
	if !proto.Equal(got, want) {
		t.Errorf("pigeon_scheduling with pools = %v, want %v", got, want)
	}
	if !sameScheduling(got, helm.TenantScheduling(true)) {
		t.Errorf("pigeon_scheduling with pools = %v, not helm.TenantScheduling(true) = %+v", got, helm.TenantScheduling(true))
	}
}

// The rendered scheduling replaces one already in the holder, and nothing is
// rendered where the coop's pigeons namespaces are not: no deployment, or no
// coop.
func TestCoopPigeonSchedulingOnlyForADeploymentsCoop(t *testing.T) {
	holder := &protoServicesConfig.Services{CoopConfig: &protoCoop.Config{PigeonScheduling: &protoCoop.PigeonScheduling{
		NodeSelector: map[string]string{"stale": "yes"},
	}}}
	if _, err := setCoopPigeonScheduling(holder, coopDeploymentConfig(), false); err != nil {
		t.Fatal(err)
	}
	if got := holder.GetCoopConfig().GetPigeonScheduling(); len(got.GetNodeSelector()) != 0 || len(got.GetTolerations()) != 1 {
		t.Errorf("pigeon_scheduling = %v, want the rendered one in place of the stale one", got)
	}

	noDeployment := coopDeploymentConfig()
	noDeployment.Deployment = ""
	noCoop := coopDeploymentConfig()
	noCoop.Topology.AppServices = nil
	for name, cfg := range map[string]*protoOperator.Config{"no deployment": noDeployment, "no coop": noCoop} {
		holder := &protoServicesConfig.Services{}
		set, err := setCoopPigeonScheduling(holder, cfg, true)
		if err != nil || set || holder.GetCoopConfig() != nil {
			t.Errorf("%s: setCoopPigeonScheduling() = %v, %v, coop_config %v; want nothing set", name, set, err, holder.GetCoopConfig())
		}
	}
}
