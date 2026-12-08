package helm

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	k8syaml "sigs.k8s.io/yaml"
)

// What every tenant pod needs to start and turn Ready on a real cluster (#61):
// on seatrials every tenant service crash-looped at its first health publish,
// advertising its bare hostname, and no tenant Stratum pod was ever created.

// renderedPod is the pod template of a rendered Deployment or StatefulSet.
type renderedPod struct {
	Kind, Namespace, Name string
	Spec                  corev1.PodSpec
}

func renderedPods(t *testing.T, objs []renderedObject) []renderedPod {
	t.Helper()
	var pods []renderedPod
	for _, o := range objs {
		if o.Kind != "Deployment" && o.Kind != "StatefulSet" {
			continue
		}
		var w struct {
			Spec struct {
				Template struct {
					Spec corev1.PodSpec `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		if err := k8syaml.Unmarshal([]byte(o.Doc), &w); err != nil {
			t.Fatalf("decoding %s: %v\n%s", o.key(), err, o.Doc)
		}
		pods = append(pods, renderedPod{o.Kind, o.Namespace, o.Name, w.Spec.Template.Spec})
	}
	if len(pods) == 0 {
		t.Fatal("no Deployment or StatefulSet rendered")
	}
	return pods
}

func isTenantNamespace(ns string) bool { return strings.HasPrefix(ns, "tac-prod-") }

// The Go chassis advertises its os.Hostname() in its health unless
// SERVICE_ADVERTISE_HOST says otherwise, and kernel refuses a host that is not
// an IP address or an FQDN: a Deployment's pod hostname (doppelganger-alpha0)
// is neither. Every pod is told the cluster FQDN it is reached at: a
// Deployment's per-replica Service, a StatefulSet pod's name under its
// headless Service.
func TestEveryPodAdvertisesItsClusterFQDN(t *testing.T) {
	objs := renderedObjects(t, generateDeployment(t, deploymentConfig("prod")))
	var tenantPods int
	for _, p := range renderedPods(t, objs) {
		if isTenantNamespace(p.Namespace) {
			tenantPods++
		}
		c := p.Spec.Containers[0]
		var got string
		var podNameFirst, found bool
		for _, e := range c.Env {
			if e.Name == "POD_NAME" && !found {
				podNameFirst = e.ValueFrom != nil && e.ValueFrom.FieldRef != nil && e.ValueFrom.FieldRef.FieldPath == "metadata.name"
			}
			if e.Name == "SERVICE_ADVERTISE_HOST" {
				got, found = e.Value, true
			}
		}
		if !found {
			t.Errorf("%s/%s/%s sets no SERVICE_ADVERTISE_HOST", p.Kind, p.Namespace, p.Name)
			continue
		}
		switch p.Kind {
		case "Deployment":
			if want := p.Name + "." + p.Namespace + ".svc.cluster.local"; got != want {
				t.Errorf("Deployment %s/%s SERVICE_ADVERTISE_HOST = %q, want %q", p.Namespace, p.Name, got, want)
			}
			findObject(t, objs, "Service", p.Namespace, p.Name)
		case "StatefulSet":
			if want := "$(POD_NAME)." + p.Name + "." + p.Namespace + ".svc.cluster.local"; got != want {
				t.Errorf("StatefulSet %s/%s SERVICE_ADVERTISE_HOST = %q, want %q", p.Namespace, p.Name, got, want)
			}
			// $(POD_NAME) expands only from a variable declared before it.
			if !podNameFirst {
				t.Errorf("StatefulSet %s/%s: POD_NAME (metadata.name) is not declared before SERVICE_ADVERTISE_HOST", p.Namespace, p.Name)
			}
			headless := decodeService(t, findObject(t, objs, "Service", p.Namespace, p.Name))
			if headless.Spec.ClusterIP != corev1.ClusterIPNone {
				t.Errorf("Service %s/%s is not headless: its pods have no DNS name", p.Namespace, p.Name)
			}
		}
	}
	if tenantPods == 0 {
		t.Fatal("no pod rendered in a tenant namespace")
	}
}

// The Rust chassis (tacplus 2.6) reads no SERVICE_ADVERTISE_HOST: its health
// advertises $HOSTNAME when its listen_address is a wildcard, and it binds that
// address, so an FQDN cannot go there. redo advertised its bare redo-0, which
// no tenant namespace resolves: every tenant Stratum failed to reach redo
// (seatrials deploy Z, #61). So a Rust service's HOSTNAME is the same FQDN.
// kernel, stratum, eventbus and blobstore read HOSTNAME as their pod name, to
// find themselves among their peers: theirs stays the kubelet's.
func TestRustChassisPodsAdvertiseTheirClusterFQDNThroughHOSTNAME(t *testing.T) {
	rust := map[string]bool{"redo": true, "gateway": true, "oauth": true, "messaging": true, "mailbox": true}
	readsPodName := map[string]bool{"kernel": true, "stratum": true, "eventbus": true, "blobstore": true}
	cfg := deploymentConfig("prod")
	cfg.Topology.MessagingNodes, cfg.Topology.MailboxNodes = 1, 1
	cfg.OptionalServices.Messaging, cfg.OptionalServices.Mailbox = true, true
	seen := map[string]bool{}
	for _, p := range renderedPods(t, renderedObjects(t, generateDeployment(t, cfg))) {
		env := map[string]string{}
		for _, e := range p.Spec.Containers[0].Env {
			env[e.Name] = e.Value
		}
		hostname, set := env["HOSTNAME"]
		// A Deployment is one per replica, <service><i>.
		svc := p.Name
		if p.Kind == "Deployment" {
			svc = strings.TrimRight(svc, "0123456789")
		}
		switch {
		case rust[svc]:
			seen[svc] = true
			if !set || hostname != env["SERVICE_ADVERTISE_HOST"] {
				t.Errorf("%s %s/%s HOSTNAME = %q (set %v), want its SERVICE_ADVERTISE_HOST %q", p.Kind, p.Namespace, p.Name, hostname, set, env["SERVICE_ADVERTISE_HOST"])
			}
		case readsPodName[svc] || strings.HasPrefix(svc, "stratum-"):
			if set {
				t.Errorf("%s %s/%s sets HOSTNAME %q: it reads HOSTNAME as its pod name", p.Kind, p.Namespace, p.Name, hostname)
			}
		}
	}
	for name := range rust {
		if !seen[name] {
			t.Errorf("%s not rendered", name)
		}
	}
}

func decodeService(t *testing.T, o renderedObject) corev1.Service {
	t.Helper()
	var s corev1.Service
	if err := k8syaml.Unmarshal([]byte(o.Doc), &s); err != nil {
		t.Fatalf("decoding %s: %v\n%s", o.key(), err, o.Doc)
	}
	return s
}

// A tenant namespace carries deploymentproxy's ResourceQuota on requests.cpu,
// requests.memory and limits.memory, so the API server refuses a pod any of
// whose containers, init containers included, leaves one of them unset: the
// tenant Stratum StatefulSets created no pod, their config-select init
// container having none.
func TestEveryTenantContainerFitsTheTenantQuota(t *testing.T) {
	objs := renderedObjects(t, generateDeployment(t, deploymentConfig("prod")))
	var stratum int
	for _, p := range renderedPods(t, objs) {
		if !isTenantNamespace(p.Namespace) {
			continue
		}
		if strings.HasPrefix(p.Name, "stratum-") {
			stratum++
		}
		for _, c := range append(append([]corev1.Container{}, p.Spec.InitContainers...), p.Spec.Containers...) {
			r := c.Resources
			for name, set := range map[string]bool{
				"requests.cpu":    !r.Requests.Cpu().IsZero(),
				"requests.memory": !r.Requests.Memory().IsZero(),
				"limits.memory":   !r.Limits.Memory().IsZero(),
			} {
				if !set {
					t.Errorf("%s %s/%s container %s sets no %s, which the tenant namespace's quota requires", p.Kind, p.Namespace, p.Name, c.Name, name)
				}
			}
		}
	}
	if stratum == 0 {
		t.Fatal("no tenant Stratum rendered")
	}
}

// The chart renders its pull secret (gitlab-registry) into the platform
// namespace only, so a tenant pod naming it names a Secret its namespace never
// has (FailedToRetrieveImagePullSecret on every tenant pod).
func TestTenantPodsNameNoPullSecretTheirNamespaceLacks(t *testing.T) {
	cfg := deploymentConfig("prod")
	cfg.GitlabRegistryToken = "token"
	objs := renderedObjects(t, generateDeployment(t, cfg))
	secrets := map[string]bool{}
	for _, o := range objs {
		if o.Kind == "Secret" {
			secrets[o.Namespace+"/"+o.Name] = true
		}
	}
	for _, p := range renderedPods(t, objs) {
		if !isTenantNamespace(p.Namespace) {
			continue
		}
		for _, s := range p.Spec.ImagePullSecrets {
			if !secrets[p.Namespace+"/"+s.Name] {
				t.Errorf("%s %s/%s names pull secret %s, which its namespace does not have", p.Kind, p.Namespace, p.Name, s.Name)
			}
		}
	}
}

// Every member's rendered bootstrap names the address its peers can resolve.
func TestMemberBootstrapAdvertisesReachableFQDN(t *testing.T) {
	charts := generateDeployment(t, deploymentConfig("prod"))
	charts.Files["values.yaml"] = []byte(strings.ReplaceAll(string(charts.Files["values.yaml"]), `config: ""`, `config: "listen_address: {host: 0.0.0.0, port: 8443}\nadvertise_host: old.example"`))
	objs := renderedObjects(t, charts)
	for _, tc := range []struct{ kind, namespace, name, service, host string }{
		{"ConfigMap", "tac-prod-a1b2c3d4", "docmanager-acme0-config", "docmanager-acme0", "docmanager-acme0.tac-prod-a1b2c3d4.svc.cluster.local"},
		{"Secret", "tac-prod", "kernel-1-config", "kernel", "kernel-1.kernel.tac-prod.svc.cluster.local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := findObject(t, objs, tc.kind, tc.namespace, tc.name)
			var data struct {
				Data       map[string]string `json:"data"`
				StringData map[string]string `json:"stringData"`
			}
			if err := k8syaml.Unmarshal([]byte(obj.Doc), &data); err != nil {
				t.Fatal(err)
			}
			config := data.Data["config.yaml"]
			if tc.kind == "Secret" {
				config = data.StringData["config.yaml"]
			}
			var bootstrap struct {
				AdvertiseHost string `json:"advertise_host"`
				ListenAddress struct {
					Host string `json:"host"`
					Port int    `json:"port"`
				} `json:"listen_address"`
			}
			if err := k8syaml.Unmarshal([]byte(config), &bootstrap); err != nil {
				t.Fatal(err)
			}
			if bootstrap.AdvertiseHost != tc.host {
				t.Errorf("advertise_host = %q, want %q", bootstrap.AdvertiseHost, tc.host)
			}
			if bootstrap.ListenAddress.Host != "0.0.0.0" || bootstrap.ListenAddress.Port != 8443 {
				t.Errorf("listen_address = %+v", bootstrap.ListenAddress)
			}
			svc := decodeService(t, findObject(t, objs, "Service", tc.namespace, tc.service))
			if tc.kind == "Secret" && svc.Spec.ClusterIP != corev1.ClusterIPNone {
				t.Error("StatefulSet service must be headless")
			}
		})
	}
}
