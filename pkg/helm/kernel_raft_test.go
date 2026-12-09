package helm

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8syaml "sigs.k8s.io/yaml"

	"github.com/tacplus-dev/operator/pkg/deployment"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	protoHost "github.com/tacplus-dev/operator/tacplus/types/sys/host"
)

// source is where a connection comes from: a pod in a namespace, or (pod nil)
// an address no pod selector matches, such as the kubelet's on the node.
type source struct {
	namespace string
	nsLabels  map[string]string
	pod       map[string]string
}

func platformPod(ns string, app string) source {
	return source{namespace: ns, nsLabels: map[string]string{"kubernetes.io/metadata.name": ns}, pod: map[string]string{"app": app}}
}

func tenantPod(dep, ns string) source {
	return source{namespace: ns, nsLabels: map[string]string{"kubernetes.io/metadata.name": ns, deployment.OwnerLabel: dep}, pod: map[string]string{"app": "docmanager-acme"}}
}

var node = source{}

func selects(t *testing.T, sel *metav1.LabelSelector, set map[string]string) bool {
	t.Helper()
	s, err := metav1.LabelSelectorAsSelector(sel)
	if err != nil {
		t.Fatalf("selector %+v: %v", sel, err)
	}
	return s.Matches(labels.Set(set))
}

// admitted evaluates the rendered NetworkPolicies as Kubernetes does: a pod no
// ingress policy selects admits everything; one that some policy selects
// admits what any rule of any of them admits.
func admitted(t *testing.T, objs []renderedObject, ns string, dst map[string]string, from source, port int) bool {
	t.Helper()
	selected := false
	for _, o := range objs {
		if o.Kind != "NetworkPolicy" || o.Namespace != ns {
			continue
		}
		np := decodePolicy(t, o)
		if !selects(t, &np.Spec.PodSelector, dst) {
			continue
		}
		selected = true
		for _, rule := range np.Spec.Ingress {
			if ruleAdmits(t, ns, rule, from, port) {
				return true
			}
		}
	}
	return !selected
}

func ruleAdmits(t *testing.T, ns string, rule networkingv1.NetworkPolicyIngressRule, from source, port int) bool {
	portOK := len(rule.Ports) == 0
	for _, p := range rule.Ports {
		if p.Port == nil || p.Port.IntValue() == port || (p.EndPort != nil && p.Port.IntValue() <= port && port <= int(*p.EndPort)) {
			portOK = true
		}
	}
	if !portOK {
		return false
	}
	if len(rule.From) == 0 {
		return true
	}
	if from.pod == nil {
		return false
	}
	for _, peer := range rule.From {
		if peer.IPBlock != nil {
			t.Fatalf("unexpected ipBlock peer %+v", peer)
		}
		nsOK := from.namespace == ns
		if peer.NamespaceSelector != nil {
			nsOK = selects(t, peer.NamespaceSelector, from.nsLabels)
		}
		podOK := peer.PodSelector == nil || selects(t, peer.PodSelector, from.pod)
		if nsOK && podOK {
			return true
		}
	}
	return false
}

var kernelPod = map[string]string{"app": "kernel"}

// Kernel's Hazelcast member port carries an unauthenticated member protocol
// holding kernel's state (#30): in a deployment only kernel's own pods reach
// it. Its gRPC port and its member port, whose door is the token (kernel#42),
// and its health port admit every source (#24). The retired Raft port (5002)
// is admitted to no one: nothing listens there since kernel#42.
func TestKernelPolicyInADeployment(t *testing.T) {
	objs := renderedObjects(t, generateDeployment(t, deploymentConfig("prod")))
	raft := int(protoKernel.DefaultRatisListenerPort)
	member := int(protoKernel.DefaultMemberListenerPort)
	hz := int(protoKernel.DefaultHazelcastListenerPort)

	np := decodePolicy(t, findObject(t, objs, "NetworkPolicy", "tac-prod", "kernel-raft"))
	if !selects(t, &np.Spec.PodSelector, kernelPod) || selects(t, &np.Spec.PodSelector, map[string]string{"app": "gateway0"}) {
		t.Errorf("kernel-raft must select kernel's pods and only them: %+v", np.Spec.PodSelector)
	}

	for _, c := range []struct {
		name string
		from source
		port int
		want bool
	}{
		{"kernel to member", platformPod("tac-prod", "kernel"), member, true},
		{"gateway to member", platformPod("tac-prod", "gateway0"), member, true},
		{"tenant to member", tenantPod("prod", "tac-prod-a1b2c3d4"), member, true},
		{"other deployment to member", platformPod("tac-dev", "kernel"), member, true},
		{"node to member", node, member, true},
		{"kernel to retired raft", platformPod("tac-prod", "kernel"), raft, false},
		{"gateway to retired raft", platformPod("tac-prod", "gateway0"), raft, false},
		{"node to retired raft", node, raft, false},
		{"gateway to grpc", platformPod("tac-prod", "gateway0"), 5000, true},
		{"tenant to grpc", tenantPod("prod", "tac-prod-a1b2c3d4"), 5000, true},
		{"other deployment to grpc", platformPod("tac-dev", "gateway0"), 5000, true},
		{"node to grpc", node, 5000, true},
		{"kernel to hazelcast", platformPod("tac-prod", "kernel"), hz, true},
		{"gateway to hazelcast", platformPod("tac-prod", "gateway0"), hz, false},
		{"tenant to hazelcast", tenantPod("prod", "tac-prod-a1b2c3d4"), hz, false},
		{"other deployment's kernel to hazelcast", platformPod("tac-dev", "kernel"), hz, false},
		{"other deployment to hazelcast", platformPod("tac-dev", "gateway0"), hz, false},
		{"node to hazelcast", node, hz, false},
		{"node to health", node, grpcHealthProbePort, true},
	} {
		if got := admitted(t, objs, "tac-prod", kernelPod, c.from, c.port); got != c.want {
			t.Errorf("%s (port %d): admitted = %v, want %v", c.name, c.port, got, c.want)
		}
	}

	// The policy is kernel's alone: no other pod is isolated by the network.
	if !admitted(t, objs, "tac-prod-a1b2c3d4", map[string]string{"app": "stratum-acme"}, platformPod("tac-dev", "gateway0"), 8443) {
		t.Error("the network isolates stratum-acme; its token is its door")
	}
	// A tenant's Stratum member port authenticates its members (stratum#17), so
	// it is no exception: no policy isolates it either.
	if !admitted(t, objs, "tac-prod-a1b2c3d4", map[string]string{"app": "stratum-acme"}, tenantPod("prod", "tac-prod-b1c2d3e4"), 5001) {
		t.Error("the network isolates stratum-acme's member port; the member port's own admission is its door")
	}
}

// Without a deployment (one namespace) the Hazelcast port is kernel's alone;
// its gRPC, member and health ports admit every source, the retired Raft port
// no one.
func TestKernelPolicyInOneNamespace(t *testing.T) {
	charts := generateTestChart(t, &protoOperator.Config{
		Namespace: "schematic",
		Topology:  &protoOperator.Topology{KernelNodes: 3, GatewayNodes: 1},
	})
	objs := renderedObjects(t, charts)
	raft := int(protoKernel.DefaultRatisListenerPort)
	member := int(protoKernel.DefaultMemberListenerPort)
	hz := int(protoKernel.DefaultHazelcastListenerPort)
	for _, c := range []struct {
		name string
		from source
		port int
		want bool
	}{
		{"kernel to member", platformPod("schematic", "kernel"), member, true},
		{"gateway to member", platformPod("schematic", "gateway0"), member, true},
		{"other namespace to member", platformPod("elsewhere", "gateway0"), member, true},
		{"node to member", node, member, true},
		{"kernel to retired raft", platformPod("schematic", "kernel"), raft, false},
		{"gateway to grpc", platformPod("schematic", "gateway0"), 5000, true},
		{"other namespace to grpc", platformPod("elsewhere", "gateway0"), 5000, true},
		{"kernel to hazelcast", platformPod("schematic", "kernel"), hz, true},
		{"gateway to hazelcast", platformPod("schematic", "gateway0"), hz, false},
		{"other namespace's kernel to hazelcast", platformPod("elsewhere", "kernel"), hz, false},
		{"node to health", node, grpcHealthProbePort, true},
	} {
		if got := admitted(t, objs, "schematic", kernelPod, c.from, c.port); got != c.want {
			t.Errorf("%s (port %d): admitted = %v, want %v", c.name, c.port, got, c.want)
		}
	}
}

// The member port is kernel's Config.member_listener, never the operator's own
// guess: the policy admits it, and kernel's pods and Services publish it.
func TestKernelMemberPortComesFromKernelConfig(t *testing.T) {
	kernel := &protoKernel.Config{MemberListener: &protoHost.Host{Host: "0.0.0.0", Port: 6003}}
	charts, err := New("test", "1.2", nil, map[string]bool{"docmanager": true}, nil).
		WithKernelConfig(kernel).Generate(deploymentConfig("prod"), 0, false)
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	objs := renderedObjects(t, charts)
	for _, from := range []source{platformPod("tac-prod", "kernel"), tenantPod("prod", "tac-prod-a1b2c3d4"), node} {
		if !admitted(t, objs, "tac-prod", kernelPod, from, 6003) {
			t.Errorf("%+v does not reach the configured member port", from)
		}
	}
	if admitted(t, objs, "tac-prod", kernelPod, platformPod("tac-prod", "gateway0"), int(protoKernel.DefaultMemberListenerPort)) {
		t.Error("the policy admits kernel's default member port, not the configured one")
	}

	var ss appsv1.StatefulSet
	if err := k8syaml.UnmarshalStrict([]byte(findObject(t, objs, "StatefulSet", "tac-prod", "kernel").Doc), &ss); err != nil {
		t.Fatal(err)
	}
	published := false
	for _, c := range ss.Spec.Template.Spec.Containers {
		for _, p := range c.Ports {
			published = published || (p.Name == "member" && p.ContainerPort == 6003)
		}
	}
	if !published {
		t.Errorf("kernel's container does not publish the member port 6003: %+v", ss.Spec.Template.Spec.Containers)
	}
	for _, name := range []string{"kernel", "kernel-0"} {
		var svc corev1.Service
		if err := k8syaml.UnmarshalStrict([]byte(findObject(t, objs, "Service", "tac-prod", name).Doc), &svc); err != nil {
			t.Fatal(err)
		}
		published := false
		for _, p := range svc.Spec.Ports {
			published = published || (p.Name == "member" && p.Port == 6003 && p.TargetPort.IntValue() == 6003)
		}
		if !published {
			t.Errorf("Service %s does not publish the member port 6003: %+v", name, svc.Spec.Ports)
		}
	}

	if got := KernelMemberPort(nil); got != int32(protoKernel.DefaultMemberListenerPort) {
		t.Errorf("KernelMemberPort(nil) = %d, want kernel's default %d", got, protoKernel.DefaultMemberListenerPort)
	}
	if got := KernelMemberPort(kernel); got != 6003 {
		t.Errorf("KernelMemberPort = %d, want 6003", got)
	}
}
