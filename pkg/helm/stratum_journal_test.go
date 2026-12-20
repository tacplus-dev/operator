package helm

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8syaml "sigs.k8s.io/yaml"
)

// Each tenant's Stratum is 3 members, every one journalling every write to
// its own claim (stratum#87, docs/DURABILITY.md "Members and claims"): a
// StatefulSet of 3 under a headless Service its seeds name, one
// ReadWriteOncePod claim per member mounted at local_journal.disk_dir, kept on
// a scale-down and deleted with the set, and fsGroup 65532 so Stratum's
// nonroot user can write it. 3 is the count when topology.stratum_members is
// unset, as here. Asserted on what helm renders, as a cluster receives it.
func TestEachTenantsStratumJournalsToItsMembersOwnClaims(t *testing.T) {
	cfg := deploymentConfig("prod")
	objs := renderedObjects(t, generateDeployment(t, cfg))

	for tenant, ns := range map[string]string{"acme": "tac-prod-a1b2c3d4", "beta": "tac-prod-b1c2d3e4"} {
		name := "stratum-" + tenant
		ss := decodeStatefulSet(t, findObject(t, objs, "StatefulSet", ns, name))

		if ss.Spec.Replicas == nil {
			t.Errorf("%s renders no replicas, want 3", name)
		} else if *ss.Spec.Replicas != 3 {
			t.Errorf("%s replicas = %d, want 3", name, *ss.Spec.Replicas)
		}
		// Parallel: the first reign needs every member present.
		if ss.Spec.PodManagementPolicy != appsv1.ParallelPodManagement {
			t.Errorf("%s podManagementPolicy = %q, want Parallel", name, ss.Spec.PodManagementPolicy)
		}

		// The seeds name every member by its stable DNS name under the
		// headless Service the set is governed by.
		if ss.Spec.ServiceName != name {
			t.Errorf("%s serviceName = %q, want %q", name, ss.Spec.ServiceName, name)
		}
		var hs corev1.Service
		if err := k8syaml.Unmarshal([]byte(findObject(t, objs, "Service", ns, name).Doc), &hs); err != nil {
			t.Fatal(err)
		}
		if hs.Spec.ClusterIP != corev1.ClusterIPNone || !hs.Spec.PublishNotReadyAddresses {
			t.Errorf("%s Service is not headless with not-ready addresses published: clusterIP %q, publishNotReadyAddresses %v", name, hs.Spec.ClusterIP, hs.Spec.PublishNotReadyAddresses)
		}
		var want []string
		for i := range 3 {
			want = append(want, fmt.Sprintf("%s-%d.%s.%s.svc.cluster.local:5001", name, i, name, ns))
		}
		if got := StratumSeedMembers(cfg, tenant); !reflect.DeepEqual(got, want) {
			t.Errorf("StratumSeedMembers(%s) = %v, want %v", tenant, got, want)
		}

		// One claim per member: ReadWriteOncePod, the zonal default class.
		if n := len(ss.Spec.VolumeClaimTemplates); n != 1 {
			t.Fatalf("%s volumeClaimTemplates = %d, want 1", name, n)
		}
		claim := ss.Spec.VolumeClaimTemplates[0]
		if claim.Name != "data" {
			t.Errorf("%s claim template %q, want data", name, claim.Name)
		}
		if !reflect.DeepEqual(claim.Spec.AccessModes, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod}) {
			t.Errorf("%s claim accessModes = %v, want [ReadWriteOncePod]", name, claim.Spec.AccessModes)
		}
		if claim.Spec.StorageClassName != nil {
			t.Errorf("%s claim storageClassName = %q, want the cluster default", name, *claim.Spec.StorageClassName)
		}
		if got := claim.Spec.Resources.Requests[corev1.ResourceStorage]; got.String() != "10Gi" {
			t.Errorf("%s claim storage = %s, want 10Gi", name, got.String())
		}

		// Kept for the tenant's life: not on a scale-down, gone with the set.
		p := ss.Spec.PersistentVolumeClaimRetentionPolicy
		if p == nil || p.WhenScaled != appsv1.RetainPersistentVolumeClaimRetentionPolicyType || p.WhenDeleted != appsv1.DeletePersistentVolumeClaimRetentionPolicyType {
			t.Errorf("%s persistentVolumeClaimRetentionPolicy = %+v, want whenScaled Retain, whenDeleted Delete", name, p)
		}

		// Mounted where local_journal.disk_dir says, writable by uid 65532.
		var mounted bool
		for _, m := range ss.Spec.Template.Spec.Containers[0].VolumeMounts {
			if m.Name == "data" {
				mounted = true
				if m.MountPath != StratumJournalDir || m.ReadOnly {
					t.Errorf("%s data mounted at %s (readOnly %v), want %s read-write", name, m.MountPath, m.ReadOnly, StratumJournalDir)
				}
			}
		}
		if !mounted {
			t.Errorf("%s mounts no claim", name)
		}
		if sc := ss.Spec.Template.Spec.SecurityContext; sc == nil || sc.FSGroup == nil || *sc.FSGroup != 65532 {
			t.Errorf("%s pod securityContext = %+v, want fsGroup 65532", name, sc)
		}
	}
}

// A Stratum member is Ready only once it is in sync with a finished reign
// (stratum#102): readiness asks grpc.health.v1 for the named service
// stratum.Reign on the plaintext health port, so a rolling update waits for
// each replaced member to rejoin a reign before it moves on. Startup still
// asks for "" (the process is up), liveness stays the TCP accept, and the
// Service still publishes not-ready addresses, which genesis needs: no member
// is Ready before the first reign. No other workload asks for stratum.Reign.
func TestStratumIsReadyOnlyInAFinishedReign(t *testing.T) {
	objs := renderedObjects(t, generateDeployment(t, deploymentConfig("prod")))

	for tenant, ns := range map[string]string{"acme": "tac-prod-a1b2c3d4", "beta": "tac-prod-b1c2d3e4"} {
		name := "stratum-" + tenant
		ss := decodeStatefulSet(t, findObject(t, objs, "StatefulSet", ns, name))
		c := ss.Spec.Template.Spec.Containers[0]

		if p := c.ReadinessProbe; p == nil || p.GRPC == nil || p.GRPC.Port != 8444 || p.GRPC.Service == nil || *p.GRPC.Service != "stratum.Reign" {
			t.Errorf("%s readinessProbe = %+v, want grpc {port: 8444, service: stratum.Reign}", name, p)
		}
		if p := c.StartupProbe; p == nil || p.GRPC == nil || p.GRPC.Port != 8444 || (p.GRPC.Service != nil && *p.GRPC.Service != "") {
			t.Errorf("%s startupProbe = %+v, want grpc {port: 8444} on the \"\" service", name, p)
		}
		if p := c.LivenessProbe; p == nil || p.TCPSocket == nil || p.TCPSocket.Port.IntValue() != 8444 || p.GRPC != nil {
			t.Errorf("%s livenessProbe = %+v, want tcpSocket {port: 8444}", name, p)
		}
	}

	var others int
	for _, o := range objs {
		if (o.Kind != "StatefulSet" && o.Kind != "Deployment") || strings.HasPrefix(o.Name, "stratum-") {
			continue
		}
		var w struct {
			Spec struct {
				Template corev1.PodTemplateSpec `json:"template"`
			} `json:"spec"`
		}
		if err := k8syaml.Unmarshal([]byte(o.Doc), &w); err != nil {
			t.Fatal(err)
		}
		for _, c := range w.Spec.Template.Spec.Containers {
			if o.Name == "kernel" || o.Name == "widgeter0" {
				if p := c.ReadinessProbe; p == nil || p.GRPC == nil || p.GRPC.Port != 8444 || (p.GRPC.Service != nil && *p.GRPC.Service != "") {
					t.Errorf("%s readinessProbe = %+v, want grpc {port: 8444} on the \"\" service", o.key(), p)
				}
			}
			for probe, p := range map[string]*corev1.Probe{"startup": c.StartupProbe, "readiness": c.ReadinessProbe, "liveness": c.LivenessProbe} {
				if p != nil && p.GRPC != nil && p.GRPC.Service != nil && *p.GRPC.Service == "stratum.Reign" {
					t.Errorf("%s %s's %s probe asks for stratum.Reign", o.key(), c.Name, probe)
				}
			}
		}
		others++
	}
	if others < 3 {
		t.Errorf("checked %d other workloads, want at least kernel, gateway0 and widgeter0", others)
	}
}
