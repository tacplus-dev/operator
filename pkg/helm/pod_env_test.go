package helm

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	k8syaml "sigs.k8s.io/yaml"

	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
)

// podEnvSources is every environment variable a pod the chart renders may
// carry, with where its value comes from (#17;
// decisions/deterministic-deployments-2026-11-02.md: env is fine when the
// uni-config says it, never when it is created directly).
//
// The first group is rendered from the uni-config: a field of it names the
// value. The second is not yet, and each names what removes it: until then a
// service built on the platform it runs reads it nowhere else.
var podEnvSources = map[string]string{
	"SERVICE_ADVERTISE_HOST": "operator.deployment (or operator.namespace): the pod's cluster FQDN",
	"HOSTNAME":               "operator.deployment (or operator.namespace): the same FQDN, for the Rust chassis",
	"WEB_ROOT":               "operator.web_root (dev mode)",
	"BLOBSTORE_PEERS":        "operator.topology.blobstore_nodes and namespace, for older blobstore images",
	"PROTO_SERVICES_OAUTH_SECRETS_APPLE_SIGNIN_KEY_P8":          "secrets.oauth_apple_signin_key_p8",
	"PROTO_SERVICES_MAILBOX_SECRETS_GMAIL_SERVICE_ACCOUNT_JSON": "secrets.mailbox_gmail_service_account_json",

	"BOOTSTRAP_CONFIG":          "not yet: the bootstrap is at 2.8's fixed path too (TestEveryBootstrapIsAtTheChassisFixedPath); it goes once every image is built on 2.8",
	"KERNEL_K8S_TOKEN_FILE":     "not yet: Config.k8s_token_file, once every image is built on 2.8 (tacplus-dev/tacplus#262)",
	"KERNEL_K8S_TOKEN_AUDIENCE": "not yet: kernel's own Config (tacplus-dev/kernel#93)",
	"JDK_JAVA_OPTIONS":          "not yet: each service's memory budget in the uni-config (PROPOSALS.md)",
	"GOMEMLIMIT":                "not yet: each service's memory budget in the uni-config (PROPOSALS.md)",
	"POD_NAME":                  "not yet: downward API, the chassis' pod identity (tacplus-dev/tacplus#1061)",
	"NODE_NAME":                 "not yet: downward API, the chassis' pod identity (tacplus-dev/tacplus#1061)",
}

// downwardAPIEnv are the only variables a pod may take from the downward API,
// until the chassis learns its identity from config.
var downwardAPIEnv = map[string]bool{"POD_NAME": true, "NODE_NAME": true}

// Every pod the chart renders, in either layout, every service enabled: service
// links are off, no env comes from a ConfigMap or Secret wholesale, and every
// variable is one podEnvSources traces to the uni-config (or names the issue
// that removes it). A secret reaches env only from its service's own Secret,
// which the chart renders from the uni-config's secrets.
func TestEveryPodEnvVarTracesToTheUniConfig(t *testing.T) {
	everything := func(cfg *protoOperator.Config) *protoOperator.Config {
		cfg.WebRoot = "/src/web"
		cfg.Dev = true
		cfg.OptionalServices = &protoOperator.OptionalServices{Oauth: true, Blobstore: true, Echo: true, Messaging: true, Mailbox: true}
		cfg.Topology.OauthNodes = 1
		cfg.Topology.BlobstoreNodes = 2
		cfg.Topology.MailboxNodes = 1
		cfg.Topology.AppServices = map[string]int32{"llmproxy": 1}
		return cfg
	}
	g := New("test", "1.2", nil, map[string]bool{"docmanager": true}, nil)
	g.SetSecrets(&protoOperatorV1.Secrets{OauthAppleSigninKeyP8: "apple-key"})
	for name, cfg := range map[string]*protoOperator.Config{
		"one namespace": everything(&protoOperator.Config{Namespace: "schematic", Tenants: []string{"acme"}, Topology: &protoOperator.Topology{KernelNodes: 3, EventbusNodes: 2, GatewayNodes: 2, OpaNodes: 1}}),
		"deployment":    everything(deploymentConfig("prod")),
	} {
		t.Run(name, func(t *testing.T) {
			charts, err := g.Generate(cfg, 1, false)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			pods := 0
			for key, doc := range renderedManifests(t, charts) {
				if !strings.HasPrefix(key, "Deployment/") && !strings.HasPrefix(key, "StatefulSet/") && !strings.HasPrefix(key, "Job/") {
					continue
				}
				var w struct {
					Spec struct {
						Template struct {
							Spec corev1.PodSpec `json:"spec"`
						} `json:"template"`
					} `json:"spec"`
				}
				if err := k8syaml.Unmarshal([]byte(doc), &w); err != nil {
					t.Fatalf("%s: %v", key, err)
				}
				pods++
				pod := w.Spec.Template.Spec
				if pod.EnableServiceLinks == nil || *pod.EnableServiceLinks {
					t.Errorf("%s: enableServiceLinks is not false: Kubernetes would set <SVC>_SERVICE_HOST variables the uni-config does not say", key)
				}
				for _, c := range append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...) {
					for _, from := range c.EnvFrom {
						t.Errorf("%s/%s: env from %+v: no env arrives wholesale", key, c.Name, from)
					}
					for _, e := range c.Env {
						if _, ok := podEnvSources[e.Name]; !ok {
							t.Errorf("%s/%s: env %s traces to no uni-config field (podEnvSources)", key, c.Name, e.Name)
						}
						if e.ValueFrom == nil {
							continue
						}
						switch {
						case e.ValueFrom.FieldRef != nil && downwardAPIEnv[e.Name]:
						case e.ValueFrom.SecretKeyRef != nil && strings.HasPrefix(e.Name, "PROTO_") && strings.HasSuffix(e.ValueFrom.SecretKeyRef.Name, "-secrets"):
						default:
							t.Errorf("%s/%s: env %s is created directly (%+v), not rendered from the uni-config", key, c.Name, e.Name, e.ValueFrom)
						}
					}
				}
			}
			if pods == 0 {
				t.Fatal("the render has no workloads")
			}
		})
	}
}

// A chassis built on tacplus 2.8 reads its bootstrap only from the fixed
// /etc/tacplus/bootstrap.yaml (tacplus-dev/tacplus#262), an older one from
// BOOTSTRAP_CONFIG: every container the chart hands a bootstrap has it at both
// until every image is built on 2.8 (#17, #75).
func TestEveryBootstrapIsAtTheChassisFixedPath(t *testing.T) {
	g := New("test", "1.2", nil, nil, nil)
	for name, cfg := range map[string]*protoOperator.Config{
		"one namespace": {Namespace: "schematic", Tenants: []string{"acme"}, Topology: &protoOperator.Topology{KernelNodes: 3, EventbusNodes: 2, GatewayNodes: 2, OpaNodes: 1}},
		"deployment":    deploymentConfig("prod"),
	} {
		t.Run(name, func(t *testing.T) {
			charts, err := g.Generate(cfg, 1, false)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			bootstraps := 0
			for key, doc := range renderedManifests(t, charts) {
				if !strings.HasPrefix(key, "Deployment/") && !strings.HasPrefix(key, "StatefulSet/") {
					continue
				}
				var w struct {
					Spec struct {
						Template struct {
							Spec corev1.PodSpec `json:"spec"`
						} `json:"template"`
					} `json:"spec"`
				}
				if err := k8syaml.Unmarshal([]byte(doc), &w); err != nil {
					t.Fatalf("%s: %v", key, err)
				}
				for _, c := range w.Spec.Template.Spec.Containers {
					var envPath string
					for _, e := range c.Env {
						if e.Name == "BOOTSTRAP_CONFIG" {
							envPath = e.Value
						}
					}
					if envPath == "" {
						continue
					}
					bootstraps++
					mounts := map[string]corev1.VolumeMount{}
					for _, m := range c.VolumeMounts {
						mounts[m.MountPath] = m
					}
					fixed, ok := mounts[bootstrapConfigPath]
					if !ok {
						t.Errorf("%s/%s: its bootstrap (BOOTSTRAP_CONFIG=%s) is not mounted at %s, where a 2.8 chassis reads it", key, c.Name, envPath, bootstrapConfigPath)
						continue
					}
					if !fixed.ReadOnly {
						t.Errorf("%s/%s: %s is mounted writable", key, c.Name, bootstrapConfigPath)
					}
				}
			}
			if bootstraps == 0 {
				t.Fatal("the render hands no container a bootstrap")
			}
		})
	}
}
