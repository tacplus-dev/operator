// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"io"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dpv1 "github.com/tacplus-dev/deploymentproxy/api/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chartutil"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/releaseutil"
	"helm.sh/helm/v3/pkg/storage"
	"helm.sh/helm/v3/pkg/storage/driver"
	helmtime "helm.sh/helm/v3/pkg/time"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	"github.com/tacplus-dev/operator/pkg/deployment"
	"github.com/tacplus-dev/operator/pkg/reconciler"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
)

// takeover is one cluster the fresh installer has installed doc on.
type takeover struct {
	cfg  *action.Configuration
	kube client.Client
}

// withTenantServices adds a platform service with rights in every tenant, and
// one of each tenant's own.
func withTenantServices(cfg *protoOperator.Config) {
	cfg.Topology.AppServices["coop"], cfg.Topology.AppServices["tenantecho"] = 1, 1
}

// takeoverDocument is the installer fixture as a pipeline assembles it from a
// generated config directory: it carries every delegate and certificate, so
// nothing is minted anew each time a process expands it.
func takeoverDocument(t *testing.T, r kernelReceipt, change func(*protoOperator.Config)) []byte {
	t.Helper()
	uc, err := ParseUniConfig(stagedInstallerFixture(t, r, ""))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "config")
	if err := ExpandUniConfig(uc, dir); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	change(cfg)
	if err := SaveSettings(dir, cfg); err != nil {
		t.Fatal(err)
	}
	digests := map[string]string{"tenantecho": "sha256:" + strings.Repeat("ab", 32)}
	maps.Copy(digests, cfg.ImageDigests)
	images, err := yaml.Marshal(map[string]any{"image_digests": digests})
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "images.yaml"), string(images))
	writeTestFile(t, filepath.Join(dir, "services", "coop.yaml"), "mode: MODE_JOBS\n")
	if err := EnsureServiceDelegates(dir, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildDeployConfigs(dir); err != nil {
		t.Fatal(err)
	}
	if uc, err = AssembleUniConfig(dir); err != nil {
		t.Fatal(err)
	}
	uc.Secrets.OauthAppleSigninKeyP8 = testAppleKey
	uc.SecretVersions["oauth_apple_signin_key_p8"] = testVersion("fleet-apple", 1)
	doc := mustUniConfigYAML(t, uc)
	if err := ValidateUniConfig(doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func legacyFleetValues(t *testing.T, values map[string]any) map[string]any {
	t.Helper()
	k := fleetKernelConfig(t, values)
	// Legacy installs predate both the namespace owner and its workload bundles.
	k.TenantNamespaceDeployment = ""
	for _, tenant := range k.Tenants {
		tenant.Workloads = nil
	}
	data, err := protoKernel.ConfigToYAML(k)
	if err != nil {
		t.Fatal(err)
	}
	out := maps.Clone(values)
	kernel := maps.Clone(values["kernel0"].(map[string]any))
	kernel["config"] = string(data)
	out["kernel0"] = kernel
	return out
}

// installTakeover runs the installer's own release step on doc, then gives the
// operator's client what that left in the cluster: the Kernel's StatefulSet,
// its claim and marker, the service inputs, and the tenants' Ready namespaces.
func installTakeover(t *testing.T, r kernelReceipt, doc []byte, legacy bool) takeover {
	t.Helper()
	marker, err := markerDocument(r.installation, r.volumeUID, "established")
	if err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kernel-installation", Namespace: r.namespace, UID: "marker", ResourceVersion: "1"},
		Data: map[string]string{"marker.json": marker}}
	cs := fake.NewClientset(cm)
	cs.PrependReactor("create", "secrets", func(ac ktesting.Action) (bool, runtime.Object, error) {
		ac.(ktesting.CreateAction).GetObject().(*corev1.Secret).UID = "input"
		return false, nil, nil
	})
	cfg := &action.Configuration{Releases: storage.Init(driver.NewMemory()), KubeClient: &kubefake.PrintingKubeClient{Out: io.Discard},
		Log: func(string, ...interface{}) {}, Capabilities: chartutil.DefaultCapabilities}
	a := cloudInstall{client: cs, fence: func(context.Context) error { return nil },
		beforeHelm: func(context.Context, string, string) error { return nil },
		fleet:      &fleetInstaller{cfg: cfg, reader: crfake.NewClientBuilder().Build()}}
	if err := a.installBound(t.Context(), r, doc, func() (kernelReceipt, error) { return r, nil }); err != nil {
		t.Fatal(err)
	}
	installed, err := cfg.Releases.Deployed("schematic")
	if err != nil {
		t.Fatal(err)
	}
	if legacy {
		// Re-render the historical release so its Secret and checksum match its values.
		cfg.Releases = storage.Init(driver.NewMemory())
		install := action.NewInstall(cfg)
		install.ReleaseName, install.Namespace = installed.Name, r.namespace
		installed, err = install.Run(installed.Chart, legacyFleetValues(t, installed.Config))
		if err != nil {
			t.Fatal(err)
		}
	}
	kube := pruneTestCluster(t, deployment.TenantTids(typedFixtureConfig()))
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-kernel-0", Namespace: r.namespace, UID: "claim"}}
	var kernel appsv1.StatefulSet
	if err := yaml.Unmarshal([]byte(manifestObjects(t, installed)["StatefulSet/tac-prod/kernel"]), &kernel); err != nil {
		t.Fatal(err)
	}
	kernel.UID = "kernel"
	kernel.Annotations = map[string]string{"meta.helm.sh/release-name": "schematic", "meta.helm.sh/release-namespace": r.namespace}
	kernel.Labels["app.kubernetes.io/managed-by"] = "Helm"
	live := []client.Object{cm.DeepCopy(), claim, &kernel}
	secrets, err := cs.CoreV1().Secrets(r.namespace).List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range secrets.Items {
		live = append(live, &secrets.Items[i])
	}
	for _, obj := range live {
		obj.SetResourceVersion("")
		if err := kube.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	return takeover{cfg, kube}
}

// reconcile is one pass of the ordinary in-cluster operator started from doc.
// It stops short only of the API connection reconciler.apply opens.
func (c takeover) reconcile(t *testing.T, doc []byte, fetch func(context.Context) (*protoKernel.TenantDirectorySnapshot, error)) error {
	t.Helper()
	uc, err := ParseUniConfig(doc)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "work")
	if err := ExpandUniConfig(uc, dir); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	directory := &kernelConfigState{fetch: fetch}
	provider := newServiceConfigProvider(dir, directory.Records, true)
	r := reconciler.New(cfg, provider, nil, pruneTestManager{c: c.kube}, zap.NewNop(), "tac-prod", CurrentSeries(), CurrentMajorMinor(), nil, nil)
	if r.ServiceSecrets, err = expandedServiceSecrets(dir, cfg); err != nil {
		t.Fatal(err)
	}
	sc, err := provider(cfg.GetTopology().GetGatewayNodes())
	if err != nil {
		t.Fatal(err)
	}
	g, err := newGenerator()
	if err != nil {
		t.Fatal(err)
	}
	charts, err := g.WithKernelConfig(sc.Kernel).WithServiceSecrets(r.ServiceSecrets).Generate(withRecordTenants(cfg, sc.Tenants, sc.TenantIds), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.ApplyCharts(t.Context(), c.cfg, charts, sc)
	return err
}

// live is what the operator could have changed of what the installer left.
func (c takeover) live(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	for _, list := range []client.ObjectList{&dpv1.TenantNamespaceList{}, &corev1.ConfigMapList{}, &corev1.SecretList{}, &corev1.PersistentVolumeClaimList{}, &appsv1.StatefulSetList{}} {
		if err := c.kube.List(t.Context(), list); err != nil {
			t.Fatal(err)
		}
		data, err := yaml.Marshal(list)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(data)
	}
	return out.String()
}

// manifestObjects is rel's manifest by kind/namespace/name, the identity Helm
// diffs two revisions by.
func manifestObjects(t *testing.T, rel *release.Release) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, doc := range releaseutil.SplitManifests(rel.Manifest) {
		var obj metav1.PartialObjectMetadata
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatal(err)
		}
		out[obj.Kind+"/"+obj.Namespace+"/"+obj.Name] = doc
	}
	return out
}

func tenantDirectory(tids map[string]string) func(context.Context) (*protoKernel.TenantDirectorySnapshot, error) {
	d := &protoKernel.TenantDirectorySnapshot{Ready: true}
	for name, tid := range tids {
		d.Tenants = append(d.Tenants, &protoKernel.TenantDirectoryEntry{Name: name, Tid: tid, Status: protoKernel.TenantStatus_TENANT_STATUS_ACTIVE})
	}
	return func(context.Context) (*protoKernel.TenantDirectorySnapshot, error) { return d, nil }
}

func (c takeover) last(t *testing.T) *release.Release {
	t.Helper()
	rel, err := c.cfg.Releases.Last("schematic")
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

// The same bound document goes through ordinary startup and the fresh
// installer. Tenant-owned Coop makes the choice observable even though
// startup validation discards its rendered chart.
func TestBoundDocumentStaging(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox", "coop")
	r := fixtureReceipt()
	r.namespace = "tac-prod"
	doc := takeoverDocument(t, r, func(cfg *protoOperator.Config) {
		withTenantServices(cfg)
		home := cfg.TenantTypes[0]
		home.Services = append(home.Services, "coop")
	})
	if err := validateUniConfigStartup(doc, true); err != nil {
		t.Fatalf("ordinary startup with installation binding: %v", err)
	}
	if err := validateUniConfigForInstallation(doc, true, &r); err == nil || !strings.Contains(err.Error(), "fresh deployment does not support tenant-owned coop") {
		t.Fatalf("expected fresh handoff refusal for the same binding, got %v", err)
	}
}

func TestFreshSharedCoop(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	r := fixtureReceipt()
	r.namespace = "tac-prod"
	doc := takeoverDocument(t, r, withTenantServices)
	c := installTakeover(t, r, doc, false)
	fleet := c.last(t)
	if got := fleetKernelConfig(t, fleet.Config).GetTenantNamespaceDeployment(); got != "prod" {
		t.Fatalf("fresh Kernel namespace owner = %q, want prod", got)
	}
	objects := manifestObjects(t, fleet)
	if objects["ServiceAccount/tac-prod/coop"] == "" {
		t.Fatal("missing shared Coop identity")
	}
	dep := objects["Deployment/tac-prod/coop0"]
	for _, want := range []string{"serviceAccountName: coop", "kubernetes-api-token", "/var/run/secrets/kubernetes.io/serviceaccount"} {
		if !strings.Contains(dep, want) {
			t.Errorf("Coop deployment missing %q", want)
		}
	}
	for key := range objects {
		if strings.HasPrefix(key, "Role/") || strings.HasPrefix(key, "RoleBinding/") || strings.HasSuffix(key, "/pigeons") {
			t.Errorf("unexpected fleet object %s", key)
		}
	}
	tenants := fleetKernelConfig(t, fleet.Config).GetTenants()
	if len(tenants) != len(typedFixtureConfig().Tenants) {
		t.Fatal("incomplete Kernel tenant inventory")
	}
	for _, tenant := range tenants {
		var docs []string
		for _, workload := range tenant.GetWorkloads() {
			docs = append(docs, workload.GetManifestYaml())
		}
		group := manifestObjects(t, &release.Release{Manifest: strings.Join(docs, "\n---\n")})
		for key := range group {
			if strings.HasPrefix(key, "Role/") || strings.HasPrefix(key, "RoleBinding/") {
				t.Errorf("unexpected Kernel workload %s", key)
			}
		}
		svc := group["Service/tac-prod-"+tenant.GetTid()+"/pigeons"]
		for _, want := range []string{"clusterIP: None", "publishNotReadyAddresses: true", `coop.tacplus.dev/pigeon: "true"`} {
			if !strings.Contains(svc, want) {
				t.Errorf("%s pigeons Service missing %q", tenant.GetName(), want)
			}
		}
	}

	// A newly approved tenant would require a real Create if sync ran.
	tids := typedFixtureConfig().TenantIds
	tids["zeta"] = "z1y2x3w4"
	before, version := c.live(t), fleet.Version
	c.kube = interceptor.NewClient(c.kube.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*dpv1.TenantNamespace); ok {
				t.Fatalf("attempted to create TenantNamespace %s during fresh refusal", obj.GetName())
			}
			return cl.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*dpv1.TenantNamespace); ok {
				t.Fatalf("attempted to delete TenantNamespace %s during fresh refusal", obj.GetName())
			}
			return cl.Delete(ctx, obj, opts...)
		},
	})
	if err := c.reconcile(t, doc, tenantDirectory(tids)); err == nil || err.Error() != "ordinary reconciliation cannot change an owner-managed release" {
		t.Fatalf("expected fresh ownership refusal, got %v", err)
	}
	if c.last(t).Version != version || c.live(t) != before {
		t.Fatal("fresh refusal changed the release or live objects")
	}
}

func TestOrdinaryOperatorRefusesKernelProvisioning(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	r := fixtureReceipt()
	r.namespace = "tac-prod"
	doc := takeoverDocument(t, r, withTenantServices)
	for _, scenario := range []string{"deployed", "failed", "interrupted", "superseded", "failed-retry", "failed-replay"} {
		t.Run(scenario, func(t *testing.T) {
			c := installTakeover(t, r, doc, false)
			fleet := c.last(t)
			noDeployed := scenario == "superseded" || scenario == "failed-retry" || scenario == "failed-replay"
			if scenario != "deployed" {
				attempt := *fleet
				ch, meta := *fleet.Chart, *fleet.Chart.Metadata
				meta.Annotations = nil
				ch.Metadata = &meta
				attempt.Chart, attempt.Version = &ch, 2
				attempt.Config = legacyFleetValues(t, fleet.Config)
				attempt.Info = &release.Info{Status: release.StatusPendingUpgrade, Description: "Preparing upgrade"}
				if scenario == "failed" {
					attempt.Info.Status = release.StatusFailed
				}
				if noDeployed {
					fleet.Info.Status = release.StatusSuperseded
					if err := c.cfg.Releases.Update(fleet); err != nil {
						t.Fatal(err)
					}
				}
				if err := c.cfg.Releases.Create(&attempt); err != nil {
					t.Fatal(err)
				}
				if scenario == "failed-replay" {
					replay := attempt
					replay.Version, replay.Info = 3, &release.Info{Status: release.StatusSuperseded, Description: "Rollback to 2"}
					if err := c.cfg.Releases.Create(&replay); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "failed-retry" || scenario == "failed-replay" {
					retry := attempt
					retry.Version, retry.Info = c.last(t).Version+1, &release.Info{Status: release.StatusFailed}
					if err := c.cfg.Releases.Create(&retry); err != nil {
						t.Fatal(err)
					}
				}
			}
			if noDeployed {
				err := applyCLIRelease(c.cfg, c.last(t).Chart, r.namespace, false, 0, nil, func(bool) error {
					t.Fatal("started syncing CLI inputs")
					return nil
				})
				if err == nil || !strings.Contains(err.Error(), "owner-managed release") {
					t.Fatalf("expected CLI ownership refusal, got %v", err)
				}
			}
			cluster := c
			c.kube = interceptor.NewClient(c.kube.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*dpv1.TenantNamespaceList); ok {
						t.Fatal("started tenant namespace synchronization")
					}
					return cl.List(ctx, list, opts...)
				},
			})
			before, version := cluster.live(t), c.last(t).Version
			err := c.reconcile(t, doc, tenantDirectory(typedFixtureConfig().TenantIds))
			if err == nil || !strings.Contains(err.Error(), "owner-managed release") {
				t.Fatalf("expected ownership refusal, got %v", err)
			}
			if c.last(t).Version != version || cluster.live(t) != before {
				t.Error("refused takeover changed the installation")
			}
		})
	}
}

func TestFreshInstallerRefusesLegacyFleet(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	r := fixtureReceipt()
	r.namespace = "tac-prod"
	doc := takeoverDocument(t, r, withTenantServices)
	c := installTakeover(t, r, doc, true)
	before := c.last(t)
	var marker corev1.ConfigMap
	if err := c.kube.Get(t.Context(), client.ObjectKey{Namespace: r.namespace, Name: "kernel-installation"}, &marker); err != nil {
		t.Fatal(err)
	}
	a := cloudInstall{client: fake.NewClientset(&marker), fleet: &fleetInstaller{cfg: c.cfg},
		fence: func(context.Context) error { return nil }}
	err := a.installBound(t.Context(), r, doc, func() (kernelReceipt, error) { return r, nil })
	if err == nil || !strings.Contains(err.Error(), "expected no prior fleet release") {
		t.Fatalf("expected existing release refusal, got %v", err)
	}
	after := c.last(t)
	if after.Version != 1 || after.Manifest != before.Manifest || after.Chart.Metadata.Annotations["tacplus.dev/ownership"] != "fleet-v1" ||
		fleetKernelConfig(t, after.Config).GetTenantNamespaceDeployment() != "" {
		t.Fatal("fresh installer changed the legacy release")
	}
}

// A legacy fleet has an installation receipt but leaves tenant namespaces
// and Coop job RBAC to the ordinary operator. It does nothing until it
// has read Kernel's tenant records.
func TestOrdinaryOperatorTakesOverLegacyFleet(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	r := fixtureReceipt()
	r.namespace = "tac-prod"
	doc := takeoverDocument(t, r, withTenantServices)
	tids := typedFixtureConfig().TenantIds
	c := installTakeover(t, r, doc, true)
	installed, before := c.last(t), c.live(t)
	k := fleetKernelConfig(t, installed.Config)
	if k.GetInstallation().GetInstallationId() != r.installation || k.GetInstallation().GetVolumeId() != r.volumeUID || k.GetTenantNamespaceDeployment() != "" {
		t.Fatal("expected a bound legacy fleet without Kernel namespace ownership")
	}
	// Ordinary staging validates this same bound document without opting
	// into a fresh handoff. The upgrade below must retain Coop's grants.
	if err := validateUniConfigStartup(doc, true); err != nil {
		t.Fatal(err)
	}
	for name, code := range map[string]codes.Code{"unread": codes.Unavailable, "refused": codes.PermissionDenied} {
		if err := c.reconcile(t, doc, func(context.Context) (*protoKernel.TenantDirectorySnapshot, error) {
			return nil, status.Error(code, name)
		}); err != nil {
			t.Fatalf("%s tenant records: %v", name, err)
		}
		if c.last(t).Version != 1 || c.live(t) != before {
			t.Fatalf("took over with tenant records %s", name)
		}
	}
	if err := c.reconcile(t, doc, tenantDirectory(tids)); err != nil {
		t.Fatal(err)
	}
	taken := c.last(t)
	if taken.Version != 2 || taken.Info.Status != release.StatusDeployed || len(taken.Chart.Metadata.Annotations) != 0 {
		t.Fatalf("revision %d is %s with annotations %v, want an ordinary deployed revision 2", taken.Version, taken.Info.Status, taken.Chart.Metadata.Annotations)
	}
	got := manifestObjects(t, taken)
	for name, want := range manifestObjects(t, installed) {
		if got[name] != want {
			t.Errorf("takeover changes %s:\n%s\nwas\n%s", name, got[name], want)
		}
		delete(got, name)
	}
	for name := range got {
		if !strings.Contains(name, "/tac-prod-") {
			t.Errorf("takeover adds %s to the platform namespace", name)
		}
	}
	for tenant, tid := range tids {
		for _, name := range []string{"StatefulSet/tac-prod-" + tid + "/stratum-" + tenant, "Deployment/tac-prod-" + tid + "/tenantecho-" + tenant + "0",
			"Role/tac-prod-" + tid + "/coop-pigeons", "RoleBinding/tac-prod-" + tid + "/coop-pigeons"} {
			if got[name] == "" {
				t.Errorf("takeover adds no %s", name)
			}
		}
	}
	if after := c.live(t); after != before {
		t.Errorf("live objects changed:\n%s\nwere\n%s", after, before)
	}
	// It is an ordinary release from here on: idle while nothing changes, and
	// a tenant approved later is deployed.
	if err := c.reconcile(t, doc, tenantDirectory(tids)); err != nil || c.last(t).Version != 2 {
		t.Fatalf("idle pass left revision %d: %v", c.last(t).Version, err)
	}
	tids = maps.Clone(tids)
	tids["zeta"] = "z1y2x3w4"
	// Simulate DeploymentProxy reporting Ready only when the operator
	// actually requests the namespace.
	c.kube = interceptor.NewClient(c.kube.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if tn, ok := obj.(*dpv1.TenantNamespace); ok {
				tn.Status.Namespace = deployment.TenantNamespace("prod", tn.Spec.Tid)
				tn.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready", LastTransitionTime: metav1.Now()}}
			}
			return cl.Create(ctx, obj, opts...)
		},
	})
	if err := c.reconcile(t, doc, tenantDirectory(tids)); err != nil {
		t.Fatal(err)
	}
	var created dpv1.TenantNamespace
	if err := c.kube.Get(t.Context(), client.ObjectKey{Namespace: r.namespace, Name: tids["zeta"]}, &created); err != nil {
		t.Fatal(err)
	}
	if created.Spec.Tid != tids["zeta"] || created.Annotations["tacplus.dev/tenant"] != "zeta" {
		t.Fatal("operator created the wrong TenantNamespace for zeta")
	}
	later := manifestObjects(t, c.last(t))
	for _, kind := range []string{"Role", "RoleBinding"} {
		if later[kind+"/tac-prod-z1y2x3w4/coop-pigeons"] == "" {
			t.Errorf("missing legacy Coop %s for newly approved tenant", kind)
		}
	}
	if c.last(t).Version != 3 || later["StatefulSet/tac-prod-z1y2x3w4/stratum-zeta"] == "" {
		t.Fatalf("revision %d has no Stratum for a tenant approved after the takeover", c.last(t).Version)
	}
	for name := range manifestObjects(t, taken) {
		if later[name] == "" {
			t.Errorf("a later deploy removes %s", name)
		}
	}
}

// Every other release stays the installer's: the takeover needs an installed,
// deployed fleet-v1 release in the same namespace and on the same line, whose
// kernel is bound to the installation and volume the document names.
func TestOrdinaryOperatorRefusesOtherFleets(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	r := fixtureReceipt()
	r.namespace = "tac-prod"
	doc := takeoverDocument(t, r, withTenantServices)
	rebound := func(change func(kernel map[string]any)) []byte {
		uc, err := ParseUniConfig(doc)
		if err != nil {
			t.Fatal(err)
		}
		var kernel map[string]any
		if err := yaml.Unmarshal([]byte(uc.Services["kernel"]), &kernel); err != nil {
			t.Fatal(err)
		}
		change(kernel)
		data, err := yaml.Marshal(kernel)
		if err != nil {
			t.Fatal(err)
		}
		uc.Services["kernel"] = string(data)
		return mustUniConfigYAML(t, uc)
	}
	const other = "11111111-2222-4333-8444-555555555555"
	for name, tc := range map[string]struct {
		doc       []byte
		installed func(*release.Release)
		attempt   func(*release.Release) // a second, failed revision
	}{
		"other-installation": {doc: rebound(func(k map[string]any) { k["installation"].(map[string]any)["installation_id"] = other })},
		"other-volume":       {doc: rebound(func(k map[string]any) { k["installation"].(map[string]any)["volume_id"] = other })},
		"unbound":            {doc: rebound(func(k map[string]any) { delete(k, "installation") })},
		"unbound-installed":  {installed: func(rel *release.Release) { rel.Config = nil }},
		"both-unbound": {doc: rebound(func(k map[string]any) { delete(k, "installation") }), installed: func(rel *release.Release) {
			kernel := rel.Config["kernel0"].(map[string]any)
			k, err := protoKernel.ConfigFromBytes([]byte(kernel["config"].(string)))
			if err != nil {
				t.Fatal(err)
			}
			k.Installation = nil
			data, err := protoKernel.ConfigToYAML(k)
			if err != nil {
				t.Fatal(err)
			}
			rel.Config = map[string]any{"kernel0": map[string]any{"config": string(data)}}
		}},
		"unknown-owner":   {installed: func(rel *release.Release) { rel.Chart.Metadata.Annotations["tacplus.dev/ownership"] = "fleet-v2" }},
		"other-line":      {installed: func(rel *release.Release) { rel.Chart.Metadata.AppVersion = "9-9" }},
		"no-line":         {installed: func(rel *release.Release) { rel.Chart.Metadata.AppVersion = "" }},
		"other-namespace": {installed: func(rel *release.Release) { rel.Namespace = "tac-other" }},
		"pending-install": {installed: func(rel *release.Release) { rel.Info.Status = release.StatusPendingInstall }},
		"pending-upgrade": {installed: func(rel *release.Release) { rel.Info.Status = release.StatusPendingUpgrade }},
		"failed":          {installed: func(rel *release.Release) { rel.Info.Status = release.StatusFailed }},
		"superseded":      {installed: func(rel *release.Release) { rel.Info.Status = release.StatusSuperseded }},
		"failed-repair":   {attempt: func(*release.Release) {}},
		"other-attempt":   {attempt: func(rel *release.Release) { rel.Chart.Metadata.Annotations, rel.Config = nil, nil }},
		"unknown-attempt": {attempt: func(rel *release.Release) {
			rel.Chart.Metadata.Annotations = map[string]string{"tacplus.dev/ownership": "fleet-v2"}
		}},
		"other-line-attempt": {attempt: func(rel *release.Release) { rel.Chart.Metadata.Annotations, rel.Chart.Metadata.AppVersion = nil, "9-9" }},
		"superseded-other-volume": {
			doc:       rebound(func(k map[string]any) { k["installation"].(map[string]any)["volume_id"] = other }),
			installed: func(rel *release.Release) { rel.Info.Status = release.StatusSuperseded },
			attempt:   func(rel *release.Release) { rel.Chart.Metadata.Annotations = nil },
		},
		"retry-other-volume": {
			doc:     rebound(func(k map[string]any) { k["installation"].(map[string]any)["volume_id"] = other }),
			attempt: func(rel *release.Release) { rel.Chart.Metadata.Annotations = nil },
		},
	} {
		t.Run(name, func(t *testing.T) {
			tids := typedFixtureConfig().TenantIds
			c := installTakeover(t, r, doc, true)
			if tc.installed != nil {
				rel, err := c.cfg.Releases.Delete("schematic", 1)
				if err != nil {
					t.Fatal(err)
				}
				tc.installed(rel)
				if err := c.cfg.Releases.Create(rel); err != nil {
					t.Fatal(err)
				}
			}
			if tc.attempt != nil {
				rel := *c.last(t)
				ch, meta := *rel.Chart, *rel.Chart.Metadata
				ch.Metadata = &meta
				rel.Version, rel.Chart, rel.Info = 2, &ch, &release.Info{Status: release.StatusFailed}
				tc.attempt(&rel)
				if err := c.cfg.Releases.Create(&rel); err != nil {
					t.Fatal(err)
				}
			}
			next := doc
			if tc.doc != nil {
				next = tc.doc
			}
			before, version := c.live(t), c.last(t).Version
			err := c.reconcile(t, next, tenantDirectory(tids))
			if err == nil || !strings.Contains(err.Error(), "owner-managed release") && !strings.Contains(err.Error(), "release line change") {
				t.Errorf("took over: %v", err)
			}
			if c.last(t).Version != version || c.live(t) != before {
				t.Error("a refused takeover changed the installation")
			}
		})
	}
}

// A takeover that fails or is cut short is finished forward, under the same
// preconditions: nothing rolls back to the installer's release, whose chart
// would delete the tenants' workloads and with them their Stratum claims.
func TestOrdinaryOperatorFinishesTakeover(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	r := fixtureReceipt()
	r.namespace = "tac-prod"
	doc := takeoverDocument(t, r, withTenantServices)
	tids := typedFixtureConfig().TenantIds
	refused := func(context.Context) (*protoKernel.TenantDirectorySnapshot, error) {
		return nil, status.Error(codes.PermissionDenied, "refused")
	}
	stale := helmtime.Time{Time: time.Now().Add(-reconciler.StalePendingReleaseAge)}
	pending := func(rel *release.Release, since helmtime.Time) *release.Release {
		cut := *rel
		cut.Info = &release.Info{Status: release.StatusPendingUpgrade, Description: "Preparing upgrade", LastDeployed: since}
		return &cut
	}
	for name, tc := range map[string]struct {
		// interrupt turns the failed attempt into what a killed operator leaves.
		interrupt   func(store *storage.Storage, installed, attempt *release.Release) error
		waits       bool
		failedAgain bool
	}{
		"failed": {},
		"interrupted": {interrupt: func(store *storage.Storage, _, rel *release.Release) error {
			return store.Update(pending(rel, stale))
		}},
		"in-progress": {waits: true, interrupt: func(store *storage.Storage, _, rel *release.Release) error {
			return store.Update(pending(rel, helmtime.Now()))
		}},
		// Helm supersedes the installer's revision just before it marks its own deployed.
		"interrupted-last": {interrupt: func(store *storage.Storage, installed, rel *release.Release) error {
			done, info := *installed, *installed.Info
			info.Status, done.Info = release.StatusSuperseded, &info
			return errors.Join(store.Update(&done), store.Update(pending(rel, stale)))
		}},
		"interrupted-retry": {failedAgain: true, interrupt: func(store *storage.Storage, _, rel *release.Release) error {
			retry := *rel
			retry.Version, retry.Info = 3, &release.Info{Status: release.StatusPendingRollback, Description: "Rollback to 2", LastDeployed: stale}
			return errors.Join(store.Update(pending(rel, stale)), store.Create(&retry))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c := installTakeover(t, r, doc, true)
			kube := c.cfg.KubeClient
			failing := &kubefake.FailingKubeClient{PrintingKubeClient: kubefake.PrintingKubeClient{Out: io.Discard}, UpdateError: errors.New("API error")}
			fail := func() {
				c.cfg.KubeClient = failing
				if err := c.reconcile(t, doc, tenantDirectory(tids)); err == nil || c.last(t).Info.Status != release.StatusFailed {
					t.Fatalf("a failed upgrade left revision %d %s: %v", c.last(t).Version, c.last(t).Info.Status, err)
				}
				c.cfg.KubeClient = kube
			}
			fail()
			attempt := c.last(t)
			installed, err := c.cfg.Releases.Deployed("schematic")
			if err != nil || installed.Version != 1 || attempt.Version != 2 {
				t.Fatalf("a failed takeover leaves revision %d over %v: %v", attempt.Version, installed, err)
			}
			if tc.interrupt != nil {
				if err := tc.interrupt(c.cfg.Releases, installed, attempt); err != nil {
					t.Fatal(err)
				}
			}
			if tc.failedAgain {
				fail()
			}
			stopped, before := c.last(t).Version, c.live(t)
			if err := c.reconcile(t, doc, refused); err != nil || c.last(t).Version != stopped {
				t.Fatalf("without the tenant records: revision %d: %v", c.last(t).Version, err)
			}
			err = c.reconcile(t, doc, tenantDirectory(tids))
			if tc.waits {
				if err == nil || !strings.Contains(err.Error(), "waiting before recovery") || c.last(t).Version != stopped {
					t.Fatalf("revision %d: %v", c.last(t).Version, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			done := c.last(t)
			if done.Version != stopped+1 || len(done.Chart.Metadata.Annotations) != 0 || done.Manifest != attempt.Manifest {
				t.Fatalf("revision %d is not the attempt's own chart", done.Version)
			}
			if deployed, err := c.cfg.Releases.DeployedAll("schematic"); err != nil || len(deployed) != 1 || deployed[0].Version != done.Version {
				t.Errorf("deployed revisions %v, want %d alone: %v", deployed, done.Version, err)
			}
			if c.live(t) != before {
				t.Error("the installation changed")
			}
			if err := c.reconcile(t, doc, tenantDirectory(tids)); err != nil || c.last(t).Version != done.Version {
				t.Fatalf("idle pass left revision %d: %v", c.last(t).Version, err)
			}
		})
	}
}

// With no tenant to deploy, the takeover changes the release's owner alone.
func TestOrdinaryOperatorTakesOverFleetWithoutTenants(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	r := fixtureReceipt()
	r.namespace = "tac-prod"
	doc := takeoverDocument(t, r, func(cfg *protoOperator.Config) {
		cfg.Tenants, cfg.TenantIds, cfg.TenantTypes, cfg.TenantTyping = nil, nil, nil, nil
	})
	c := installTakeover(t, r, doc, true)
	for _, tid := range typedFixtureConfig().TenantIds {
		if err := c.kube.Delete(t.Context(), &dpv1.TenantNamespace{ObjectMeta: metav1.ObjectMeta{Name: tid, Namespace: r.namespace}}); err != nil {
			t.Fatal(err)
		}
	}
	installed := c.last(t)
	if err := c.reconcile(t, doc, tenantDirectory(nil)); err != nil {
		t.Fatal(err)
	}
	if taken := c.last(t); taken.Version != 2 || taken.Info.Status != release.StatusDeployed || len(taken.Chart.Metadata.Annotations) != 0 || taken.Manifest != installed.Manifest {
		t.Fatalf("revision %d is %s with annotations %v, want the installed objects under an ordinary chart", taken.Version, taken.Info.Status, taken.Chart.Metadata.Annotations)
	}
}
