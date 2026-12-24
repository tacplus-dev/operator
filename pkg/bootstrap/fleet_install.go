// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"

	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/releaseutil"
	"helm.sh/helm/v3/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/tacplus-dev/operator/pkg/helm"
)

type freshRelease struct {
	charts  *helm.Charts
	values  map[string]any
	secrets helm.ServiceSecrets
}

type fleetInstaller struct {
	cfg     *action.Configuration
	reader  client.Reader
	edgeUID types.UID
}

// FreshFleetTarget binds a single protected installation to independently
// pinned infrastructure. ClusterID is logical, ClusterUID identifies kube-system.
type FreshFleetTarget struct {
	ProjectID, PipelineID                                      string
	ClusterID, ClusterUID, InstallationID                      string
	Namespace, NamespaceUID, OwnerNamespace, OwnerNamespaceUID string
	StorageClass, StorageClassUID, Driver, DriverUID           string
	PreservedEdgeUID                                           types.UID
}

// FreshFleetAuthority is supplied by the supervisor: the protected pipeline
// job that runs cmd/fresh-install with reviewed pins.
type FreshFleetAuthority struct {
	Fence      func(context.Context) error
	Retain     func(ctx context.Context, receiptUID, configSHA256 string) error
	BeforeHelm func(ctx context.Context, receiptUID, configSHA256 string) error
}

// InstallFreshFleet is called only by the protected pipeline job that
// supervises a fresh installation (cmd/fresh-install). That job is the
// supervisor: it pins every identity in reviewed input, bounds the run with
// its deadline, and is the only writer while it runs. How other writers and
// traffic are kept out, during the run and after a failure, is the job's
// operational decision; this library cannot observe it. Fence must refuse
// once the job can no longer vouch for that, at the latest at its deadline.
// Retain must durably confirm the receipt before initialization.
// BeforeHelm confirms the established marker, claim, receipt and retained
// record before any Helm write.
// Both receive the same receipt UID and lowercase hex SHA256 of the bound document.
// A failure leaves a partial installation that a reviewed reconcile job removes.
// Return the sensitive document and receipt UID only on verified success.
func InstallFreshFleet(ctx context.Context, config *rest.Config, source []byte, target FreshFleetTarget,
	auth FreshFleetAuthority,
) ([]byte, string, error) {
	a := target.install()
	a.fence, a.retain, a.beforeHelm = auth.Fence, auth.Retain, auth.BeforeHelm
	return a.installFleet(ctx, config, source, target.PreservedEdgeUID)
}

func (target FreshFleetTarget) install() cloudInstall {
	return cloudInstall{
		clusterUID: target.ClusterUID, owner: target.OwnerNamespace, ownerUID: target.OwnerNamespaceUID,
		projectID: target.ProjectID, pipelineID: target.PipelineID, class: target.StorageClass,
		classUID: target.StorageClassUID, driverUID: target.DriverUID,
		target: kernelReceipt{cluster: target.ClusterID, namespace: target.Namespace, namespaceUID: target.NamespaceUID,
			installation: target.InstallationID, driver: target.Driver},
	}
}

// installFleet runs under the protected pipeline job's authority. The fence
// is checked before every write, including uncertain Helm writes. Never
// upgrade, roll back or uninstall an existing release here.
func (a cloudInstall) installFleet(ctx context.Context, config *rest.Config, source []byte, edgeUID types.UID) ([]byte, string, error) {
	if _, ok := ctx.Deadline(); !ok || !a.validFreshTarget() || config == nil || ctx.Err() != nil || a.fence == nil || a.retain == nil || a.beforeHelm == nil || a.fence(ctx) != nil {
		return nil, "", errors.New("missing protected installation authority")
	}
	var err error
	a.client, err = kubernetes.NewForConfig(config)
	if err != nil {
		return nil, "", errors.New("invalid installer client")
	}
	meta, err := metadata.NewForConfig(config)
	if err != nil || a.preflight(ctx, meta) != nil {
		return nil, "", errors.New("fresh installer preflight failed")
	}
	reader, err := client.New(config, client.Options{})
	if err != nil {
		return nil, "", errors.New("invalid fleet reader")
	}
	ns := a.target.namespace
	// Helm uses background requests even during a synchronous install. Check
	// the job context and independent fence before sending each write.
	config = rest.CopyConfig(config)
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return &fleetTransport{ctx: ctx, fence: a.fence, next: next}
	})
	cfg := new(action.Configuration)
	if err := cfg.Init(&cliGetter{cfg: config, namespace: ns}, ns, "secret", func(string, ...interface{}) {}); err != nil {
		return nil, "", errors.New("invalid fleet installer")
	}
	if _, err := cfg.Releases.Last("schematic"); !errors.Is(err, driver.ErrReleaseNotFound) {
		return nil, "", errors.New("cannot confirm unused fleet release")
	}
	a.fleet = &fleetInstaller{cfg: cfg, reader: reader, edgeUID: edgeUID}
	return a.run(ctx, source)
}

type fleetTransport struct {
	ctx   context.Context
	fence func(context.Context) error
	next  http.RoundTripper
}

func (t *fleetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.ctx.Err() != nil || (req.Method != http.MethodGet && req.Method != http.MethodHead && t.fence(t.ctx) != nil) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("fleet installation fence lost")
	}
	return t.next.RoundTrip(req)
}

func (a cloudInstall) installBound(ctx context.Context, r kernelReceipt, doc []byte, owner func() (kernelReceipt, error)) error {
	f := a.fleet
	marker, err := markerDocument(r.installation, r.volumeUID, "established")
	if err != nil || r.receiptUID == "" || r.markerUID == "" || owner == nil {
		return errors.New("missing established installation")
	}
	check := func() error {
		m, err := a.client.CoreV1().ConfigMaps(r.namespace).Get(ctx, "kernel-installation", metav1.GetOptions{})
		if err != nil || !validMarkerObject(m, r.namespace) || string(m.UID) != r.markerUID || m.Data["marker.json"] != marker {
			return errors.New("established installation marker changed")
		}
		if got, err := owner(); err != nil || got != r {
			return errors.New("installation owner changed")
		}
		if _, err := f.cfg.Releases.Last("schematic"); !errors.Is(err, driver.ErrReleaseNotFound) {
			return errors.New("expected no prior fleet release")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return a.fence(ctx)
	}
	if err := check(); err != nil {
		return err
	}
	guard := &freshGuard{ctx: ctx, namespace: r.namespace, edgeUID: f.edgeUID, reader: f.reader, check: check}
	staged, ch, err := a.previewFleet(ctx, r, doc, guard)
	if err != nil {
		return err
	}
	secrets := a.client.CoreV1().Secrets(r.namespace)
	if a.beforeHelm == nil || check() != nil ||
		a.beforeHelm(ctx, r.receiptUID, configDigest(doc)) != nil || check() != nil {
		return errors.New("established installation unconfirmed before Helm")
	}
	for name, data := range staged.secrets {
		if err := check(); err != nil {
			return err
		}
		created, err := secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: r.namespace}, Data: data}, metav1.CreateOptions{})
		if err != nil || created.UID == "" || created.Name != name || created.Namespace != r.namespace || created.DeletionTimestamp != nil || len(created.OwnerReferences) != 0 || !maps.EqualFunc(created.Data, data, bytes.Equal) {
			return errors.New("fresh service input creation unconfirmed")
		}
	}
	install := action.NewInstall(f.cfg)
	install.ReleaseName, install.Namespace = "schematic", r.namespace
	install.DisableHooks = true
	install.SkipCRDs = true
	install.PostRenderer = guard
	// Synchronous Run does not return with an install goroutine still writing.
	rev, err := install.Run(ch, staged.values)
	if err != nil || rev == nil || rev.Info == nil || rev.Info.Status != release.StatusDeployed || rev.Version != 1 || len(rev.Hooks) != 0 ||
		a.fence(ctx) != nil || guard.checkPreserved() != nil {
		return errors.New("fresh fleet installation unconfirmed; keep traffic fenced")
	}
	// Helm may return success after failing to persist the final revision.
	latest, err := f.cfg.Releases.Last("schematic")
	if err != nil || latest == nil || latest.Info == nil || latest.Info.Status != release.StatusDeployed ||
		latest.Version != 1 || latest.Namespace != r.namespace || latest.Manifest != rev.Manifest ||
		latest.Chart == nil || latest.Chart.Metadata == nil || latest.Chart.Metadata.Annotations["tacplus.dev/ownership"] != "fleet-v1" ||
		ctx.Err() != nil || a.fence(ctx) != nil {
		return errors.New("fresh fleet revision unconfirmed")
	}
	return nil
}

// Helm's Secret driver stores base64-encoded gzipped release JSON. The
// encoder is private, so compare this calculation to the driver in tests.
func encodedReleaseSize(rel *release.Release) (int, error) {
	data, err := json.Marshal(rel)
	if err != nil {
		return 0, err
	}
	var compressed bytes.Buffer
	w, err := gzip.NewWriterLevel(&compressed, gzip.BestCompression)
	if err != nil {
		return 0, err
	}
	if _, err := w.Write(data); err != nil {
		return 0, err
	}
	if err := w.Close(); err != nil {
		return 0, err
	}
	return base64.StdEncoding.EncodedLen(compressed.Len()), nil
}

func checkReleaseSize(rel *release.Release) error {
	size, err := encodedReleaseSize(rel)
	if err != nil {
		return errors.New("cannot measure Helm release")
	}
	if size > corev1.MaxSecretSize {
		return errors.New("Helm release exceeds the Kubernetes Secret size limit")
	}
	return nil
}

// previewFleet renders the bound document exactly as the install will and
// refuses collisions, hooks, exposure and existing service inputs. It only reads.
func (a cloudInstall) previewFleet(ctx context.Context, r kernelReceipt, doc []byte, guard *freshGuard) (freshRelease, *chart.Chart, error) {
	var staged freshRelease
	if err := stageUniConfig(doc, true, &r, &staged); err != nil {
		return staged, nil, errors.New("invalid bound installation document")
	}
	files := make([]*loader.BufferedFile, 0, len(staged.charts.Files))
	for name, data := range staged.charts.Files {
		files = append(files, &loader.BufferedFile{Name: name, Data: data})
	}
	ch, err := loader.LoadFiles(files)
	if err != nil || ch.Metadata.Annotations["tacplus.dev/ownership"] != "fleet-v1" || len(ch.CRDObjects()) != 0 {
		return staged, nil, errors.New("expected fleet-only chart")
	}
	// Reject collisions, hooks and any other exposure before creating even
	// the existing per-service inputs. Repeat the guard in the actual install.
	preview := action.NewInstall(new(action.Configuration))
	preview.ClientOnly, preview.DryRun, preview.SkipCRDs = true, true, true
	preview.ReleaseName, preview.Namespace = "schematic", r.namespace
	preview.PostRenderer = guard
	rendered, err := preview.Run(ch, staged.values)
	if err != nil || len(rendered.Hooks) != 0 {
		// A Helm error can quote rendered values. Name only the guard's refusal.
		if guard.refused != nil {
			return staged, nil, fmt.Errorf("fresh fleet render refused: %w", guard.refused)
		}
		return staged, nil, errors.New("fresh fleet render refused")
	}
	if err := checkReleaseSize(rendered); err != nil {
		return staged, nil, err
	}
	// The ordinary reconciler syncs ServiceSecretsFor inputs outside Helm.
	// The fresh owner can only create them and cannot adopt or update an old
	// Secret. Stop on an ambiguous response and leave recovery to the owner.
	for name := range staged.secrets {
		if _, err := a.client.CoreV1().Secrets(r.namespace).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			return staged, nil, fmt.Errorf("expected absent service input Secret/%s", name)
		}
	}
	return staged, ch, nil
}

// Check the actual render. A previous release may have left objects carrying
// matching Helm annotations. Only the independently pinned edge may survive.
type freshGuard struct {
	ctx       context.Context
	namespace string
	edgeUID   types.UID
	reader    client.Reader
	check     func() error
	edge      *corev1.Service
	refused   error
}

func (g *freshGuard) Run(buf *bytes.Buffer) (*bytes.Buffer, error) {
	out, err := g.run(buf)
	g.refused = err
	return out, err
}

func (g *freshGuard) run(buf *bytes.Buffer) (*bytes.Buffer, error) {
	g.edge = nil
	for _, raw := range releaseutil.SplitManifests(buf.String()) {
		var obj metav1.PartialObjectMetadata
		if err := yaml.Unmarshal([]byte(raw), &obj); err != nil || obj.GetNamespace() != g.namespace || obj.GetName() == "" {
			return nil, errors.New("unexpected fresh fleet object")
		}
		switch obj.APIVersion + "/" + obj.Kind {
		case "v1/ConfigMap", "v1/Secret", "v1/ServiceAccount", "v1/PersistentVolumeClaim",
			"apps/v1/Deployment", "apps/v1/StatefulSet", "policy/v1/PodDisruptionBudget",
			"rbac.authorization.k8s.io/v1/Role", "rbac.authorization.k8s.io/v1/RoleBinding",
			"networking.k8s.io/v1/NetworkPolicy":
		case "v1/Service":
			var svc corev1.Service
			if yaml.UnmarshalStrict([]byte(raw), &svc) != nil {
				return nil, errors.New("invalid fleet service")
			}
			if svc.Name == "gateway-edge" {
				if g.edge != nil || !validEdge(&svc) {
					return nil, errors.New("invalid gateway edge")
				}
				g.edge = &svc
				if g.edgeUID != "" {
					continue
				}
			} else if !internalService(&svc) {
				return nil, errors.New("unexpected service exposure")
			}
		default:
			return nil, errors.New("unexpected fleet resource kind")
		}
		kind, name := obj.Kind, obj.GetName()
		if err := g.reader.Get(g.ctx, client.ObjectKeyFromObject(&obj), &obj); !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("cannot confirm absence of prior fleet object %s/%s", kind, name)
		}
	}
	if err := g.checkPreserved(); err != nil {
		return nil, err
	}
	if err := g.check(); err != nil {
		return nil, err
	}
	return buf, nil
}

// Non-edge Services are internal or headless. Never allow arbitrary
// service annotations to request another cloud endpoint.
func internalService(s *corev1.Service) bool {
	spec := s.Spec
	if len(s.Annotations) != 0 || (spec.Type != "" && spec.Type != corev1.ServiceTypeClusterIP) ||
		(spec.ClusterIP != "" && spec.ClusterIP != corev1.ClusterIPNone) {
		return false
	}
	for _, port := range spec.Ports {
		if port.NodePort != 0 {
			return false
		}
	}
	return reflect.DeepEqual(spec, corev1.ServiceSpec{Type: spec.Type, ClusterIP: spec.ClusterIP, Ports: spec.Ports,
		PublishNotReadyAddresses: spec.PublishNotReadyAddresses, Selector: spec.Selector})
}

// Accept only the generator's internal ClusterIP shape. Never let Helm
// change exposure, even briefly, before the post-install identity check.
func validEdge(edge *corev1.Service) bool {
	spec := edge.Spec
	if len(edge.Annotations) != 1 || edge.Annotations["cloud.google.com/neg"] == "" || len(spec.Ports) != 1 || len(edge.OwnerReferences) != 0 || len(edge.Finalizers) != 0 {
		return false
	}
	port := spec.Ports[0]
	if port.Protocol == "" {
		port.Protocol = corev1.ProtocolTCP
		spec.Ports[0] = port
	}
	return reflect.DeepEqual(spec, corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP,
		Selector: map[string]string{helm.EdgePodLabel: "gateway"},
		Ports:    []corev1.ServicePort{{Name: "https", Port: port.Port, TargetPort: port.TargetPort, Protocol: corev1.ProtocolTCP}}})
}

func (g *freshGuard) checkPreserved() error {
	if g.edgeUID == "" {
		return nil
	}
	var live corev1.Service
	if g.edge == nil || g.reader.Get(g.ctx, client.ObjectKeyFromObject(g.edge), &live) != nil ||
		live.UID != g.edgeUID || live.DeletionTimestamp != nil || len(live.OwnerReferences) != 0 ||
		live.Labels["app.kubernetes.io/managed-by"] != "Helm" || live.Annotations["meta.helm.sh/release-name"] != "schematic" ||
		live.Annotations["meta.helm.sh/release-namespace"] != g.namespace || live.Spec.Type != corev1.ServiceTypeClusterIP ||
		live.Spec.LoadBalancerIP != "" || len(live.Spec.LoadBalancerSourceRanges) != 0 || live.Spec.ExternalTrafficPolicy != "" ||
		live.Spec.LoadBalancerClass != nil || live.Spec.AllocateLoadBalancerNodePorts != nil || live.Spec.HealthCheckNodePort != 0 ||
		live.Spec.ClusterIP == "" || live.Spec.ClusterIP == "None" || len(live.Spec.ExternalIPs) != 0 ||
		!maps.Equal(live.Spec.Selector, g.edge.Spec.Selector) || len(live.Spec.Ports) != 1 || len(g.edge.Spec.Ports) != 1 ||
		!reflect.DeepEqual(live.Spec.Ports, g.edge.Spec.Ports) ||
		live.Annotations["cloud.google.com/neg"] != g.edge.Annotations["cloud.google.com/neg"] {
		return errors.New("gateway edge handoff unconfirmed")
	}
	for key := range live.Annotations {
		switch key {
		case "meta.helm.sh/release-name", "meta.helm.sh/release-namespace", "cloud.google.com/neg", "cloud.google.com/neg-status":
		default:
			return errors.New("unexpected gateway edge annotation")
		}
	}
	return nil
}
