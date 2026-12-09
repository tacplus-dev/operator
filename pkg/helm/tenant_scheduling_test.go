package helm

import (
	"maps"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// podScheduling reads a rendered pod spec's placement back as a Scheduling.
func podScheduling(spec corev1.PodSpec) Scheduling {
	var s Scheduling
	for _, t := range spec.Tolerations {
		s.Tolerations = append(s.Tolerations, Toleration{Key: t.Key, Operator: string(t.Operator), Value: t.Value, Effect: string(t.Effect)})
	}
	if len(spec.NodeSelector) > 0 {
		s.NodeSelector = maps.Clone(spec.NodeSelector)
	}
	return s
}

// The coop is told TenantScheduling for its pigeon Jobs (#89): it must be
// exactly what the chart renders on the tenant's Deployments and
// StatefulSets, with pools and without, so a pigeon schedules wherever the
// tenant's other pods do.
func TestTenantSchedulingIsWhatTheTenantWorkloadsRender(t *testing.T) {
	for _, nodePools := range []bool{false, true} {
		manifests := renderedManifests(t, generateNodePoolsChart(t, nodePools))
		want := TenantScheduling(nodePools)
		tenant := 0
		for key, doc := range manifests {
			var spec corev1.PodSpec
			switch {
			case strings.HasPrefix(key, "Deployment/"):
				var d appsv1.Deployment
				decodeManifest(t, map[string]string{key: doc}, key, &d)
				spec = d.Spec.Template.Spec
			case strings.HasPrefix(key, "StatefulSet/"):
				var s appsv1.StatefulSet
				decodeManifest(t, map[string]string{key: doc}, key, &s)
				spec = s.Spec.Template.Spec
			default:
				continue
			}
			if !strings.Contains(key, "-acme") {
				continue
			}
			tenant++
			if got := podScheduling(spec); !reflect.DeepEqual(got, want) {
				t.Errorf("nodePools=%v: %s schedules as %+v, TenantScheduling is %+v", nodePools, key, got, want)
			}
		}
		if tenant == 0 {
			t.Fatalf("nodePools=%v: the chart rendered no tenant workload to compare with", nodePools)
		}
	}
}

// TenantScheduling, spelled out: the arch toleration alone without pools; with
// them, the tenant pool's taint tolerated and the pool selected. No affinity:
// a Job's single pod has no replicas to spread.
func TestTenantScheduling(t *testing.T) {
	arch := Toleration{Key: "kubernetes.io/arch", Operator: "Equal", Value: "arm64", Effect: "NoSchedule"}
	if got, want := TenantScheduling(false), (Scheduling{Tolerations: []Toleration{arch}}); !reflect.DeepEqual(got, want) {
		t.Errorf("TenantScheduling(false) = %+v, want %+v", got, want)
	}
	want := Scheduling{
		Tolerations:  []Toleration{arch, {Key: NodePoolLabel, Operator: "Equal", Value: TenantPool, Effect: "NoSchedule"}},
		NodeSelector: map[string]string{NodePoolLabel: TenantPool},
	}
	if got := TenantScheduling(true); !reflect.DeepEqual(got, want) {
		t.Errorf("TenantScheduling(true) = %+v, want %+v", got, want)
	}
}

// schedulingLines renders the bytes the chart rendered before the placement
// became a Scheduling (#89): moving it changed no workload.
func TestSchedulingLinesBytes(t *testing.T) {
	const arch = `      tolerations:
      - key: kubernetes.io/arch
        operator: Equal
        value: arm64
        effect: NoSchedule
`
	for _, tc := range []struct {
		pool, want string
	}{
		{"", arch},
		{CorePool, arch + `      nodeSelector:
        tacplus.dev/pool: core
`},
		{TenantPool, arch + `      - key: tacplus.dev/pool
        operator: Equal
        value: tenant
        effect: NoSchedule
      nodeSelector:
        tacplus.dev/pool: tenant
`},
	} {
		if got := schedulingLines(serviceSpec{NodePool: tc.pool}); got != tc.want {
			t.Errorf("schedulingLines(pool %q) =\n%s\nwant\n%s", tc.pool, got, tc.want)
		}
	}
}
