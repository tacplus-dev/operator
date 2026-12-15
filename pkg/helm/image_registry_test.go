package helm

import (
	"reflect"
	"strings"
	"testing"

	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// Without local_images the chart pulls each service's released image from its
// tacplus-dev home, ghcr.io/tacplus-dev/<service>, the image its release
// publishes (tacplus-dev/tacplus#180). A pinned digest replaces the tag there
// too.
func TestReleasedImagesComeFromTacplusDev(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology: &protoOperator.Topology{
			KernelNodes: 1,
			OpaNodes:    1,
		},
		ImageDigests: map[string]string{"kernel": digest},
	})

	values := chartFile(t, charts, "values.yaml")
	for _, want := range []string{
		"kernel:\n  image: ghcr.io/tacplus-dev/kernel@" + digest + "\n",
		"opa:\n  image: ghcr.io/tacplus-dev/opa:latest\n",
	} {
		if !strings.Contains(values, want) {
			t.Errorf("values.yaml missing %q\n--- values.yaml ---\n%s", want, values)
		}
	}
}

// local_images is the only source of local-images mode: the same Config
// renders the same chart whatever SCHEMATIC_LOCAL_IMAGES the process inherits,
// so a fleet document names the same images in a local shell and in a pod
// (#17). Held both ways: with the field unset the variable selects no local
// image and no Always pull, and with it set the variable does not replace its
// registry.
func TestAmbientLocalImagesEnvDoesNotChangeTheChart(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	for _, tc := range []struct {
		name, localImages string
		want              []string
	}{
		{"released", "", []string{
			"imagePullPolicy: IfNotPresent\n",
			"kernel:\n  image: ghcr.io/tacplus-dev/kernel@" + digest + "\n",
			"opa:\n  image: ghcr.io/tacplus-dev/opa:latest\n",
		}},
		{"local", "localhost:5001", []string{
			"imagePullPolicy: Always\n",
			"kernel:\n  image: localhost:5001/schematic/kernel@" + digest + "\n",
			"opa:\n  image: localhost:5001/schematic/opa:local\n",
		}},
		{"local, shared image store", "1", []string{
			"imagePullPolicy: Always\n",
			"kernel:\n  image: schematic/kernel@" + digest + "\n",
			"opa:\n  image: schematic/opa:local\n",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			render := func() *Charts {
				return generateTestChart(t, &protoOperator.Config{
					Namespace: "schematic",
					Topology: &protoOperator.Topology{
						KernelNodes: 1,
						OpaNodes:    1,
					},
					ImageDigests: map[string]string{"kernel": digest},
					LocalImages:  tc.localImages,
				})
			}
			t.Setenv("SCHEMATIC_LOCAL_IMAGES", "")
			without := render()
			t.Setenv("SCHEMATIC_LOCAL_IMAGES", "ambient.example:5000")
			with := render()
			if !reflect.DeepEqual(without.Files, with.Files) {
				t.Error("SCHEMATIC_LOCAL_IMAGES in the environment changed the chart rendered for the same Config")
			}
			values := chartFile(t, with, "values.yaml")
			for _, want := range tc.want {
				if !strings.Contains(values, want) {
					t.Errorf("values.yaml missing %q\n--- values.yaml ---\n%s", want, values)
				}
			}
			if strings.Contains(values, "ambient.example") {
				t.Errorf("values.yaml names the environment's registry\n--- values.yaml ---\n%s", values)
			}
		})
	}
}

// The node-pool and pod labels are tacplus.dev's: the cluster that provisions
// the pools labels and taints its nodes with NodePoolLabel.
func TestNodeLabelsAreTacplusDev(t *testing.T) {
	if NodePoolLabel != "tacplus.dev/pool" {
		t.Errorf("NodePoolLabel = %q, want tacplus.dev/pool", NodePoolLabel)
	}
	if ServicePodLabel != "tacplus.dev/service" {
		t.Errorf("ServicePodLabel = %q, want tacplus.dev/service", ServicePodLabel)
	}
}

func TestLocalImagesRequiresRepositoryPrefix(t *testing.T) {
	g := New("test", "1.2", nil, nil, nil)
	for _, value := range []string{
		"https://registry.example/project", "registry.example:bad/project",
		"registry.example//project", "registry.example/project:tag",
		"registry.example/team\nextra: value", "registry.example/../team",
		strings.Repeat("a", 256),
	} {
		cfg := seaTrialsConfig()
		cfg.LocalImages = value
		if _, err := g.Generate(cfg, 1, false); err == nil || !strings.Contains(err.Error(), "local_images") {
			t.Errorf("expected local_images validation failure for %q, got %v", value, err)
		}
	}
	if err := protoOperator.ValidateConfig(&protoOperator.Config{LocalImages: strings.Repeat("a", 256)}); err == nil {
		t.Error("generated validator accepted oversized local_images")
	}
}
