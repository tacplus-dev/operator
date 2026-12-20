package helm

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	k8syaml "sigs.k8s.io/yaml"

	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

func decodeStatefulSet(t *testing.T, o renderedObject) appsv1.StatefulSet {
	t.Helper()
	var ss appsv1.StatefulSet
	if err := k8syaml.Unmarshal([]byte(o.Doc), &ss); err != nil {
		t.Fatalf("decoding %s: %v\n%s", o.key(), err, o.Doc)
	}
	return ss
}

// Fresh fleets journal to Stratum's own claims, even in the single-namespace layout.
func TestNoStandaloneRedo(t *testing.T) {
	single := deploymentConfig("")
	single.Namespace = "schematic"
	empty := deploymentConfig("prod")
	empty.Tenants, empty.TenantIds, empty.Topology.AppServices = nil, nil, nil
	for _, cfg := range []*protoOperator.Config{deploymentConfig("prod"), single, empty} {
		for _, o := range renderedObjects(t, generateDeployment(t, cfg)) {
			if strings.HasPrefix(o.Name, "redo") {
				t.Errorf("%s still references standalone redo", o.key())
			}
		}
	}
}
