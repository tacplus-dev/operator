package helm

import (
	"encoding/base64"
	"strings"
	"testing"

	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
)

func TestLegacyOperatorChartConfigAndImagesRollout(t *testing.T) {
	vals := func(images string) map[string]interface{} {
		return map[string]interface{}{"config": map[string]interface{}{"settings": "topology: {}", "crypto": "pki: {}", "images": images}}
	}
	_, a := renderOperatorChart(t, vals("image-a"))
	_, b := renderOperatorChart(t, vals("image-b"))
	if a.Spec.Template.Annotations["checksum/config-images"] == "" || a.Spec.Template.Annotations["checksum/config-images"] == b.Spec.Template.Annotations["checksum/config-images"] {
		t.Fatal("images change must roll the operator")
	}
	for _, v := range a.Spec.Template.Spec.Volumes {
		if v.Secret != nil && v.Secret.SecretName == "uni-config" && (v.Secret.Optional == nil || !*v.Secret.Optional) {
			t.Fatal("default chart requires uni-config")
		}
	}
}

func TestLegacySecretsRemainPipelineOwned(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{Namespace: "schematic", Topology: &protoOperator.Topology{KernelNodes: 1, OauthNodes: 1}})
	if _, ok := charts.Files["templates/oauth/secrets.yaml"]; ok {
		t.Fatal("chart must not own service secrets")
	}
	if _, ok := charts.Files["templates/pipeline-secrets.yaml"]; !ok {
		t.Fatal("pipeline secrets manifest missing")
	}
	if !strings.Contains(string(charts.Files["templates/oauth/deployment.yaml"]), "oauth-pipeline-secrets") {
		t.Fatal("oauth must use pipeline-owned secret")
	}
}

func TestBlobstoreLegacyPeerEnvironment(t *testing.T) {
	g := New("test", "1.2", nil, nil, nil)
	cfg := &protoOperator.Config{Namespace: "schematic", Topology: &protoOperator.Topology{KernelNodes: 1, BlobstoreNodes: 2}, OptionalServices: &protoOperator.OptionalServices{Blobstore: true}}
	charts, err := g.Generate(cfg, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(charts.Files["templates/blobstore/statefulset.yaml"]), "name: BLOBSTORE_PEERS") {
		t.Fatal("legacy blobstore needs peer environment")
	}
}

func TestUniConfigSecretsNeverEnterHelmChart(t *testing.T) {
	g := New("test", "1.2", nil, nil, nil)
	g.SetSecrets(&protoOperatorV1.Secrets{OauthAppleSigninKeyP8: "review-secret-value"})
	charts, err := g.Generate(&protoOperator.Config{Namespace: "schematic", Topology: &protoOperator.Topology{KernelNodes: 1, OauthNodes: 1}}, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range charts.Files {
		if strings.Contains(string(data), "review-secret-value") || strings.Contains(string(data), base64.StdEncoding.EncodeToString([]byte("review-secret-value"))) {
			t.Errorf("%s contains a service secret", path)
		}
	}
}

func TestUniConfigBlobstoreKeepsLegacyPeerEnvironment(t *testing.T) {
	g := New("test", "1.2", nil, nil, nil)
	g.SetSecrets(&protoOperatorV1.Secrets{})
	cfg := &protoOperator.Config{Namespace: "schematic", Topology: &protoOperator.Topology{KernelNodes: 1, BlobstoreNodes: 2}, OptionalServices: &protoOperator.OptionalServices{Blobstore: true}}
	charts, err := g.Generate(cfg, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(charts.Files["templates/blobstore/statefulset.yaml"]), "name: BLOBSTORE_PEERS") {
		t.Fatal("blobstore needs peer environment for older images")
	}
}
