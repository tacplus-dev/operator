package helm

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// podEnvSources is every environment variable a pod the chart renders may
// carry, with where its value comes from (#17; tacplus-dev/roadmap
// decisions/deterministic-deployments-2026-11-02.md: an env var is fine when
// the operator renders it from a uni-config field, never when it is created
// directly: no downward API, no service links, no secret in env).
//
// The first group is rendered from a uni-config field. The second is the
// "not yet" list: each names the image that still reads it and what removes
// it. An entry leaves this list in the change that stops rendering it.
var podEnvSources = map[string]string{
	"WEB_ROOT": "operator.web_root: the dev render's gateway serves the webapp from that host directory",

	"BOOTSTRAP_CONFIG":          "not yet: kernel's Bootstrap.parseConfigArg reads it (until kernel#93 is on the fleet) and opa's main.go reads its policies from that file; every other image reads the fixed /etc/tacplus/bootstrap.yaml (tacplus#262)",
	"KERNEL_K8S_TOKEN_AUDIENCE": "not yet: kernel's ClusterServer.kubernetesTokenAudience reads it; kernel#93 moves it to kernel's Config.k8s_token_audience",
	"JDK_JAVA_OPTIONS":          "not yet: the JVM's heap; #17 step 9 makes it a typed memory budget in the uni-config",
	"GOMEMLIMIT":                "not yet: the Go runtime's soft limit; #17 step 9 makes it a typed memory budget in the uni-config",
	"BLOBSTORE_PEERS":           "not yet: no blobstore release reads it (Config.peers since blobstore#10, which the operator does not render yet); goes when the operator renders Config.peers",
	"PROTO_SERVICES_OAUTH_SECRETS_APPLE_SIGNIN_KEY_P8":          "not yet: a secretKeyRef to oauth-pipeline-secrets; #17 step 2 mounts the Secret at SECRETS_PATH",
	"PROTO_SERVICES_MAILBOX_SECRETS_GMAIL_SERVICE_ACCOUNT_JSON": "not yet: a secretKeyRef to mailbox-pipeline-secrets; #17 step 2 mounts the Secret at SECRETS_PATH",
}

// seaTrialsConfig is fleet-seatrials' deploy/bootstrap/operator.yaml in shape:
// one of everything, two tenants, the app services the fleet runs (tenantecho
// tenant-owned), the dev render.
func seaTrialsConfig() *protoOperator.Config {
	return &protoOperator.Config{
		Dev:              true,
		Deployment:       "seatrials",
		Fqdn:             "seatrials.tacplus.dev",
		Port:             443,
		SpiffePrefix:     "tacplus.dev",
		OptionalServices: &protoOperator.OptionalServices{Oauth: true},
		Tenants:          []string{"alpha", "beta"},
		TenantIds:        map[string]string{"alpha": "741kqltx", "beta": "ewqybj38"},
		Topology: &protoOperator.Topology{
			KernelNodes: 1, EventbusNodes: 1, GatewayNodes: 1, OauthNodes: 1, OpaNodes: 1, StratumMembers: 1,
			AppServices: map[string]int32{"llmproxy": 1, "doppelganger": 1, "tenantecho": 1, "coop": 1},
		},
	}
}

// Every pod the chart renders, in the sea-trials shape and with every service
// and every env-bearing option on: service links are off, nothing arrives
// through envFrom or the downward API, and every variable is on podEnvSources.
// The only valueFrom is a service's own pipeline Secret (step 2 of #17 ends
// that too).
func TestEveryPodEnvVarTracesToTheUniConfig(t *testing.T) {
	everything := deploymentConfig("prod")
	everything.Dev = true
	everything.WebRoot = "/src/web"
	everything.OptionalServices = &protoOperator.OptionalServices{Oauth: true, Blobstore: true, Echo: true, Messaging: true, Mailbox: true}
	everything.Topology.EchoNodes, everything.Topology.MessagingNodes, everything.Topology.MailboxNodes = 1, 1, 1
	for name, c := range map[string]struct {
		cfg         *protoOperator.Config
		tenantOwned map[string]bool
	}{
		"sea trials": {seaTrialsConfig(), map[string]bool{"tenantecho": true}},
		"everything": {everything, map[string]bool{"docmanager": true}},
	} {
		t.Run(name, func(t *testing.T) {
			charts, err := New("test", "1.2", nil, c.tenantOwned, nil).Generate(c.cfg, 0, false)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			objs := renderedObjects(t, charts)
			rendered := map[string]bool{}
			for _, o := range objs {
				switch o.Kind {
				case "Pod", "ReplicaSet", "DaemonSet", "Job", "CronJob", "ReplicationController":
					t.Errorf("%s: a pod template renderedPods (and so this test) does not see", o.key())
				}
			}
			for _, p := range renderedPods(t, objs) {
				where := p.Kind + "/" + p.Namespace + "/" + p.Name
				if p.Spec.EnableServiceLinks == nil || *p.Spec.EnableServiceLinks {
					t.Errorf("%s: enableServiceLinks is not false: Kubernetes would add <SVC>_SERVICE_HOST variables the uni-config does not say", where)
				}
				for _, ctr := range append(append([]corev1.Container{}, p.Spec.InitContainers...), p.Spec.Containers...) {
					for _, from := range ctr.EnvFrom {
						t.Errorf("%s/%s: env from %+v: no env arrives wholesale", where, ctr.Name, from)
					}
					for _, e := range ctr.Env {
						rendered[e.Name] = true
						if _, ok := podEnvSources[e.Name]; !ok {
							t.Errorf("%s/%s: env %s traces to no uni-config field and is on no \"not yet\" list (podEnvSources)", where, ctr.Name, e.Name)
						}
						if e.ValueFrom == nil {
							continue
						}
						ref := e.ValueFrom.SecretKeyRef
						if ref == nil || !strings.HasPrefix(e.Name, "PROTO_") || !strings.HasSuffix(ref.Name, "-pipeline-secrets") {
							t.Errorf("%s/%s: env %s is created directly (%+v), not rendered from the uni-config", where, ctr.Name, e.Name, e.ValueFrom)
						}
					}
				}
			}
			// An entry nothing renders any more leaves podEnvSources: the list
			// says what pods carry, not what they once did.
			if name == "everything" {
				for env := range podEnvSources {
					if !rendered[env] {
						t.Errorf("podEnvSources lists %s, which no pod carries: take it off", env)
					}
				}
			}
		})
	}
}
