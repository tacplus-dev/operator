// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package helm

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	k8syaml "sigs.k8s.io/yaml"

	protoOauth "github.com/tacplus-dev/operator/tacplus/types/services/oauth"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// Decode the manifest as the pipeline sees it. Comparing the entry maps also
// detects obsolete keys such as "env".
type manifestSecret struct {
	Name      string              `json:"name"`
	Workloads []string            `json:"workloads"`
	Entries   []map[string]string `json:"entries"`
}

func TestSecretsFileInBothWorkloadPaths(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		path, workloads := "deployment", []string{"deployment/widget0", "deployment/widget1"}
		if stateful {
			path, workloads = "statefulset", []string{"statefulset/widget"}
		}
		t.Run(path, func(t *testing.T) {
			widget := serviceSpec{
				Name: "widget", Replicas: 2, Image: "widget:test", HasGRPC: true, ListenPort: 8443,
				IsStatefulSet: stateful, HasPVC: stateful, Storage: "1Gi", ServiceAccountName: "widget",
				SecretFields: []secretField{{"api_key", "WIDGET_API_KEY"}, {"token", "WIDGET_TOKEN"}},
			}
			charts := secretsTestChart(t, widget, serviceSpec{Name: "plain", Replicas: 1, IsStatefulSet: stateful})
			checkSecretsChart(t, charts, []manifestSecret{{
				Name: "widget-pipeline-secrets", Workloads: workloads,
				Entries: []map[string]string{{"key": "api_key", "gitlabVariable": "WIDGET_API_KEY"}, {"key": "token", "gitlabVariable": "WIDGET_TOKEN"}},
			}})
		})
	}
}

func TestEmptyPipelineSecretsManifest(t *testing.T) {
	checkSecretsChart(t, secretsTestChart(t, serviceSpec{Name: "plain", Replicas: 1}), []manifestSecret{})
}

func secretsTestChart(t *testing.T, services ...serviceSpec) *Charts {
	t.Helper()
	g := New("test", "1.2", nil, nil, nil)
	cfg := &protoOperator.Config{Namespace: "schematic"}
	charts := &Charts{Files: map[string][]byte{}}
	if err := g.addChartYAML(charts, cfg); err != nil {
		t.Fatal(err)
	}
	if err := g.addHelpers(charts); err != nil {
		t.Fatal(err)
	}
	charts.Files["values.yaml"] = []byte(`global: {namespace: schematic, imagePullPolicy: IfNotPresent}
widget: {image: "widget:test", storage: 1Gi}
widget0: {config: ""}
widget1: {config: ""}
plain: {image: "plain:test"}
plain0: {config: ""}
`)
	for _, svc := range services {
		if err := g.addService(charts, cfg, svc); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := pipelineSecretsConfigMap(services)
	if err != nil {
		t.Fatal(err)
	}
	charts.Files["templates/pipeline-secrets.yaml"] = manifest
	return charts
}

func TestPipelineSecretsManifestCoversEveryDeclarer(t *testing.T) {
	oauth := manifestSecret{
		Name: "oauth-pipeline-secrets", Workloads: []string{"deployment/oauth0"},
		Entries: []map[string]string{{"key": "apple_signin_key_p8", "gitlabVariable": "APPLE_SIGNIN_KEY_P8"}},
	}
	// The operator generates oauth's Secrets type. Check its declared keys
	// against the service contract as well as the pipeline manifest.
	oauthFields := (&protoOauth.Secrets{}).ProtoReflect().Descriptor().Fields()
	for _, entry := range oauth.Entries {
		if oauthFields.ByName(protoreflect.Name(entry["key"])) == nil {
			t.Errorf("oauth.Secrets has no field %s", entry["key"])
		}
	}
	mailbox := manifestSecret{
		Name: "mailbox-pipeline-secrets", Workloads: []string{"deployment/mailbox0"},
		Entries: []map[string]string{{"key": "gmail_service_account_json", "gitlabVariable": "CREW_MAIL_SA_KEY_JSON"}},
	}
	t.Run("sea trials", func(t *testing.T) {
		charts := generateTestChartWithTenantOwned(t, seaTrialsConfig(), map[string]bool{"tenantecho": true})
		checkSecretsChart(t, charts, []manifestSecret{oauth})
	})
	t.Run("everything", func(t *testing.T) {
		cfg := everythingConfig()
		cfg.Topology.OauthNodes = 2
		oauth.Workloads = append(oauth.Workloads, "deployment/oauth1")
		checkSecretsChart(t, generateDeployment(t, cfg), []manifestSecret{oauth, mailbox})
	})
}

func checkSecretsChart(t *testing.T, charts *Charts, want []manifestSecret) {
	t.Helper()
	objs := renderedObjects(t, charts)
	consumers := map[string]manifestSecret{}
	for _, secret := range want {
		for _, wl := range secret.Workloads {
			consumers[wl] = secret
		}
	}
	foundManifest := false
	for _, obj := range objs {
		if obj.Kind == "ConfigMap" && obj.Name == "schematic-pipeline-secrets" {
			foundManifest = true
			var cm corev1.ConfigMap
			if err := k8syaml.Unmarshal([]byte(obj.Doc), &cm); err != nil {
				t.Fatal(err)
			}
			var got []manifestSecret
			dec := json.NewDecoder(strings.NewReader(cm.Data["secrets.json"]))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&got); err != nil || !json.Valid([]byte(cm.Data["secrets.json"])) || !reflect.DeepEqual(got, want) {
				t.Errorf("secrets.json = %s, want %+v (decode error %v)", cm.Data["secrets.json"], want, err)
			}
			continue
		}
		for _, secret := range want {
			wl := strings.ToLower(obj.Kind) + "/" + obj.Name
			if !slices.Contains(secret.Workloads, wl) && strings.Contains(obj.Doc, secret.Name) {
				t.Errorf("%s mentions the pipeline-owned Secret %s", obj.key(), secret.Name)
			}
		}
	}
	if !foundManifest {
		t.Fatal("no schematic-pipeline-secrets ConfigMap")
	}
	for _, pod := range renderedPods(t, objs) {
		wl := strings.ToLower(pod.Kind) + "/" + pod.Name
		secret, consumes := consumers[wl]
		delete(consumers, wl)
		t.Run(wl, func(t *testing.T) {
			if consumes {
				checkSecretsPod(t, pod.Spec, secret)
				return
			}
			for _, volume := range pod.Spec.Volumes {
				if volume.Name == "pipeline-secrets" || volume.Name == "secrets-file" {
					t.Errorf("unexpected volume %s", volume.Name)
				}
			}
			for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
				if c.Name == "secrets-file" {
					t.Error("unexpected secrets-file container")
				}
				for _, m := range c.VolumeMounts {
					if m.Name == "pipeline-secrets" || m.Name == "secrets-file" || m.MountPath == "/etc/tacplus/secrets.yaml" {
						t.Errorf("unexpected secret mount %+v", m)
					}
				}
			}
		})
	}
	if len(consumers) > 0 {
		t.Errorf("manifest names workloads the chart did not render: %v", consumers)
	}
	values := chartFile(t, charts, "values.yaml")
	for _, field := range []string{"appleSigninKeyP8", "apple_signin_key_p8", "gmailServiceAccountJson", "gmail_service_account_json"} {
		if strings.Contains(values, field) {
			t.Errorf("values.yaml carries secret field %s", field)
		}
	}
}

func checkSecretsPod(t *testing.T, spec corev1.PodSpec, secret manifestSecret) {
	t.Helper()
	wantCommand := []string{"sh", "-c", secretsFileScript, "secrets-file", "/pipeline-secrets", "/secrets-file/secrets.yaml", "65532"}
	var wantItems []corev1.KeyToPath
	for _, e := range secret.Entries {
		wantCommand = append(wantCommand, e["key"])
		wantItems = append(wantItems, corev1.KeyToPath{Key: e["key"], Path: e["key"]})
	}
	volumes := map[string]corev1.Volume{}
	for _, v := range spec.Volumes {
		volumes[v.Name] = v
	}
	s := volumes["pipeline-secrets"].Secret
	if s == nil || s.SecretName != secret.Name || s.DefaultMode == nil || *s.DefaultMode != 0400 || !reflect.DeepEqual(s.Items, wantItems) {
		t.Errorf("pipeline-secrets = %+v, want %s mode 0400 with items %+v", s, secret.Name, wantItems)
	}
	d := volumes["secrets-file"].EmptyDir
	if d == nil || d.Medium != corev1.StorageMediumMemory || d.SizeLimit == nil || d.SizeLimit.Value() != 1<<20 {
		t.Errorf("secrets-file volume = %+v, want a 1Mi memory emptyDir", d)
	}
	initCount := 0
	for _, c := range spec.InitContainers {
		if c.Name != "secrets-file" {
			continue
		}
		initCount++
		if c.Image != "busybox:1.36" || !slices.Equal(c.Command, wantCommand) || len(c.Args) != 0 {
			t.Errorf("unexpected init image or invocation: %s %q %q", c.Image, c.Command, c.Args)
		}
		sc := c.SecurityContext
		if sc == nil || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem ||
			sc.Capabilities == nil || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) || !slices.Equal(sc.Capabilities.Add, []corev1.Capability{"CHOWN"}) {
			t.Errorf("unexpected init security context: %+v", sc)
		}
		if c.Resources.Requests.Cpu().MilliValue() != 10 || c.Resources.Requests.Memory().Value() != 16<<20 || c.Resources.Limits.Memory().Value() != 32<<20 {
			t.Errorf("unexpected init resources: %+v", c.Resources)
		}
		wantMounts := []corev1.VolumeMount{
			{Name: "pipeline-secrets", MountPath: "/pipeline-secrets", ReadOnly: true},
			{Name: "secrets-file", MountPath: "/secrets-file"},
		}
		if !reflect.DeepEqual(c.VolumeMounts, wantMounts) {
			t.Errorf("init mounts = %+v, want %+v", c.VolumeMounts, wantMounts)
		}
	}
	if initCount != 1 {
		t.Errorf("got %d secrets-file init containers, want 1", initCount)
	}
	mainMount := corev1.VolumeMount{Name: "secrets-file", MountPath: "/etc/tacplus/secrets.yaml", SubPath: "secrets.yaml", ReadOnly: true}
	if len(spec.Containers) == 0 || !slices.ContainsFunc(spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool {
		return reflect.DeepEqual(m, mainMount)
	}) {
		t.Errorf("main container missing mount %+v", mainMount)
	}
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		if len(c.EnvFrom) != 0 {
			t.Errorf("%s uses envFrom", c.Name)
		}
		for _, e := range c.Env {
			if e.ValueFrom != nil {
				t.Errorf("%s env %s uses valueFrom", c.Name, e.Name)
			}
		}
		for _, m := range c.VolumeMounts {
			if c.Name != "secrets-file" && m.Name == "pipeline-secrets" {
				t.Errorf("%s mounts the raw pipeline Secret", c.Name)
			}
		}
	}
}

func TestSecretsFileScriptWritesTheSecretsMessage(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh is not on PATH")
	}
	in := t.TempDir()
	out := filepath.Join(t.TempDir(), "secrets.yaml")
	const pem = "-----BEGIN PRIVATE KEY-----\nMIGT...\n-----END PRIVATE KEY-----\n"
	const account = "  {\n    \"project_id\": \"crew\"\n  }"
	for key, contents := range map[string]string{"apple_signin_key_p8": pem, "gmail_service_account_json": account, "empty_one": ""} {
		if err := os.WriteFile(filepath.Join(in, key), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(keys ...string) {
		t.Helper()
		args := []string{"-c", secretsFileScript, "secrets-file", in, out, strconv.Itoa(os.Getuid())}
		cmd := exec.Command(sh, append(args, keys...)...)
		if log, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("secrets-file: %v\n%s", err, log)
		}
	}
	run("apple_signin_key_p8", "gmail_service_account_json", "empty_one", "missing_one")
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0400 {
		t.Errorf("secrets.yaml mode = %o, want 0400", info.Mode().Perm())
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"apple_signin_key_p8": pem, "gmail_service_account_json": account + "\n"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("decoded Secrets = %q, want %q", got, want)
	}

	// An init retry replaces the old read-only file. With all fields absent
	// or empty, the chassis must still receive a serialized empty message.
	run("empty_one", "missing_one")
	data, err = os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := yaml.Unmarshal(data, &got); err != nil || got == nil || len(got) != 0 {
		t.Errorf("secrets.yaml = %q, want an empty YAML map (decode error %v)", data, err)
	}
}
