package helm

import (
	"slices"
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

// A chassis advertises its os.Hostname() in its health unless its bootstrap
// says otherwise, and kernel refuses a host that is not an IP address or an
// FQDN: a Deployment's pod hostname (doppelganger-alpha0) is neither, and a
// StatefulSet member's bare name (kernel-0) resolves in no tenant namespace
// (#61). Every pod's bootstrap names the cluster FQDN it is reached at
// (BootstrapPods' advertise_host, tacplus#1061): a Deployment's per-replica
// Service, a StatefulSet member's name under its headless Service. The chart
// renders that Service, and tells the pod nothing through env: no chassis the
// fleet builds reads SERVICE_ADVERTISE_HOST or HOSTNAME for it (#17).
func TestEveryPodAdvertisesItsClusterFQDN(t *testing.T) {
	cfg := deploymentConfig("prod")
	objs := renderedObjects(t, generateDeployment(t, cfg))
	advertised := map[string][]string{}
	for _, p := range New("test", "1.2", nil, map[string]bool{"docmanager": true}, nil).BootstrapPods(cfg) {
		advertised[p.Workload] = append(advertised[p.Workload], p.AdvertiseHost)
	}
	var tenantPods int
	for _, p := range renderedPods(t, objs) {
		if isTenantNamespace(p.Namespace) {
			tenantPods++
		}
		for _, e := range p.Spec.Containers[0].Env {
			if e.Name == "SERVICE_ADVERTISE_HOST" || e.Name == "HOSTNAME" {
				t.Errorf("%s/%s/%s sets %s: its bootstrap's advertise_host says the host", p.Kind, p.Namespace, p.Name, e.Name)
			}
		}
		switch p.Kind {
		case "Deployment":
			workload := strings.TrimRight(p.Name, "0123456789")
			want := p.Name + "." + p.Namespace + ".svc.cluster.local"
			if !slices.Contains(advertised[workload], want) {
				t.Errorf("Deployment %s/%s: no bootstrap advertises %s; %s's advertise %v", p.Namespace, p.Name, want, workload, advertised[workload])
			}
			findObject(t, objs, "Service", p.Namespace, p.Name)
		case "StatefulSet":
			if p.Name == "kernel" {
				continue
			}
			want := p.Name + "-0." + p.Name + "." + p.Namespace + ".svc.cluster.local"
			if !slices.Contains(advertised[p.Name], want) {
				t.Errorf("StatefulSet %s/%s: no bootstrap advertises %s; its members advertise %v", p.Namespace, p.Name, want, advertised[p.Name])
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
