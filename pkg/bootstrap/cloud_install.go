// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tacplus-dev/operator/pkg/deployment"
	protoOperatorV1 "github.com/tacplus-dev/operator/tacplus/types/services/operatorv1"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
)

var errAttached = errors.New("kernel volume not detached")

const cloudReceiptName = "kernel-installation-receipt"

// FreshReceiptName is the immutable installation receipt ConfigMap that the
// fresh installer creates in the owner namespace before Retain.
const FreshReceiptName = cloudReceiptName

// FreshReceiptKeys are the receipt's keys. Every one is set when Retain runs.
func FreshReceiptKeys() []string {
	return []string{"version", "purpose", "project_id", "pipeline_id", "cluster_uid", "owner_namespace_uid", "namespace", "namespace_uid",
		"installation_id", "claim_name", "claim_uid", "volume_name", "volume_uid", "storage_class", "driver", "handle", "marker_uid", "config_sha256"}
}

// EstablishedMarker is the marker.json an established installation carries
// before BeforeHelm runs.
func EstablishedMarker(installationID, volumeUID string) (string, error) {
	return markerDocument(installationID, volumeUID, "established")
}

// cloudInstall is restricted to a fresh, disposable, single-member Kernel.
// The protected job supplies independently pinned identities, a fence
// checked before every write, and retention of the receipt UID and bound
// configuration digest outside the cluster before initialization. These pins do not
// prove provider disk identity. Only the protected pipeline job's
// cmd/fresh-install reaches it, through InstallFreshFleet and the read-only
// CheckFreshFleet.
type cloudInstall struct {
	fleet                                                                          *fleetInstaller
	client                                                                         kubernetes.Interface
	clusterUID, owner, ownerUID, projectID, pipelineID, class, classUID, driverUID string
	target                                                                         kernelReceipt
	fence                                                                          func(context.Context) error
	retain                                                                         func(ctx context.Context, receiptUID, configSHA256 string) error
	beforeHelm                                                                     func(ctx context.Context, receiptUID, configSHA256 string) error
	bind                                                                           func(context.Context, kernelReceipt) error
	initialize                                                                     func(context.Context, kernelReceipt, []byte) error
	verify                                                                         func(context.Context, kernelReceipt, []byte) ([]byte, error)
}

func (a cloudInstall) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := a.fence(ctx); err != nil {
		return err
	}
	if err := a.checkTarget(ctx, false); err != nil {
		return err
	}
	if err := a.checkStopped(ctx); err != nil {
		return err
	}
	return a.fence(ctx)
}

func (a cloudInstall) validTarget() bool {
	r := a.target
	return a.clusterUID != "" && a.owner != "" && a.ownerUID != "" &&
		!strings.HasPrefix(a.owner, r.namespace) && a.owner != "default" && !strings.HasPrefix(a.owner, "kube-") &&
		r.namespace != "kube-system" && r.namespace != "" && r.namespaceUID != "" &&
		a.class != "" && a.classUID != "" && a.driverUID != "" && r.driver != ""
}

func (a cloudInstall) checkTarget(ctx context.Context, preflight bool) error {
	for name, uid := range map[string]string{"kube-system": a.clusterUID, a.owner: a.ownerUID, a.target.namespace: a.target.namespaceUID} {
		ns, err := a.client.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
		if err != nil || string(ns.UID) != uid || ns.DeletionTimestamp != nil || ns.Status.Phase != corev1.NamespaceActive {
			return errors.New("unexpected installation namespace identity")
		}
	}
	sc, err := a.client.StorageV1().StorageClasses().Get(ctx, a.class, metav1.GetOptions{})
	if err != nil || string(sc.UID) != a.classUID || sc.DeletionTimestamp != nil || sc.Provisioner != a.target.driver ||
		ptr.Deref(sc.ReclaimPolicy, "") != corev1.PersistentVolumeReclaimDelete || ptr.Deref(sc.VolumeBindingMode, "") != storagev1.VolumeBindingWaitForFirstConsumer {
		return errors.New("expected approved disposable delayed-binding storage class")
	}
	driver, err := a.client.StorageV1().CSIDrivers().Get(ctx, a.target.driver, metav1.GetOptions{})
	if err != nil || string(driver.UID) != a.driverUID || driver.DeletionTimestamp != nil || !ptr.Deref(driver.Spec.AttachRequired, false) {
		return errors.New("expected pinned attachment-tracked CSI driver")
	}
	if preflight {
		// A provisioner might fill in the filesystem type later. Its defaults
		// cannot be proven from the class before the fresh volume exists.
		policy := ptr.Deref(driver.Spec.FSGroupPolicy, "")
		if policy != storagev1.FileFSGroupPolicy && (policy != storagev1.ReadWriteOnceWithFSTypeFSGroupPolicy ||
			strings.TrimSpace(sc.Parameters["csi.storage.k8s.io/fstype"]) == "") {
			return errors.New("cannot confirm filesystem group ownership from storage class and driver")
		}
	}
	return nil
}

func (a cloudInstall) checkStopped(ctx context.Context) error {
	pods, err := a.client.CoreV1().Pods(a.target.namespace).List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil || len(pods.Items) != 0 || pods.Continue != "" {
		return errors.New("expected stopped installation namespace")
	}
	return nil
}

func (a cloudInstall) checkFresh(ctx context.Context) error {
	for ns, name := range map[string]string{a.owner: cloudReceiptName, a.target.namespace: "kernel-installation"} {
		if _, err := a.client.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			return errors.New("cannot prove absence of prior installation")
		}
	}
	return nil
}

// Only the successful Create response supplies the claim UID. An existing
// claim, a preselected volume or an ambiguous response requires investigation.
func (a cloudInstall) claim(ctx context.Context) (kernelReceipt, error) {
	r := a.target
	c := a.client.CoreV1()
	if err := a.checkFresh(ctx); err != nil {
		return kernelReceipt{}, err
	}
	if err := a.check(ctx); err != nil {
		return kernelReceipt{}, err
	}
	pvc, err := c.PersistentVolumeClaims(r.namespace).Create(ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data-kernel-0", Namespace: r.namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &a.class, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("4Gi")}},
		}}, metav1.CreateOptions{})
	if err != nil {
		return kernelReceipt{}, err
	}
	r.claimUID = string(pvc.UID)
	if r.claimUID == "" || pvc.Name != "data-kernel-0" || pvc.Namespace != r.namespace || pvc.Spec.VolumeName != "" || pvc.Spec.Selector != nil ||
		ptr.Deref(pvc.Spec.StorageClassName, "") != a.class || !freshKernelClaim(pvc, r.claimUID) || len(pvc.OwnerReferences) != 0 {
		return kernelReceipt{}, errors.New("unexpected fresh claim Create response")
	}
	// The API clears status on Create. Wait for the controller's first
	// observation without ever accepting a replacement or prebound claim.
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		if err := a.fence(ctx); err != nil {
			return false, err
		}
		live, err := c.PersistentVolumeClaims(r.namespace).Get(ctx, pvc.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if !freshKernelClaim(live, r.claimUID) || live.Spec.VolumeName != "" || live.Spec.Selector != nil ||
			ptr.Deref(live.Spec.StorageClassName, "") != a.class || len(live.OwnerReferences) != 0 {
			return false, errors.New("fresh kernel claim changed before scheduling")
		}
		switch live.Status.Phase {
		case "":
			return false, nil
		case corev1.ClaimPending:
			return true, nil
		default:
			return false, errors.New("unexpected initial claim phase")
		}
	})
	return r, err
}

func (a cloudInstall) detached(ctx context.Context, r kernelReceipt) (string, error) {
	pv, err := kernelVolume(ctx, a.client.CoreV1(), r.namespace, r.installation, r.claimUID)
	if err != nil {
		return "", err
	}
	if !r.matches(pv) || pv.Spec.StorageClassName != a.class || pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete ||
		pv.Annotations["pv.kubernetes.io/provisioned-by"] != r.driver {
		return "", errors.New("unexpected disposable kernel volume")
	}
	if err := a.checkDetach(ctx, map[string]string{pv.Name: r.handle}); err != nil {
		return "", err
	}
	return pv.Name, nil
}

// The map keys are PV names as used by VolumeAttachments. Nodes report
// CSI driver and handle instead. Even a pending attachment is a refusal.
func (a cloudInstall) checkDetach(ctx context.Context, volumes map[string]string) error {
	attachments, err := a.client.StorageV1().VolumeAttachments().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	if attachments.Continue != "" {
		return errors.New("incomplete attachment inventory")
	}
	for _, att := range attachments.Items {
		source := att.Spec.Source
		if inline := source.InlineVolumeSpec; inline != nil && inline.CSI != nil && inline.CSI.Driver == a.target.driver {
			for _, handle := range volumes {
				if inline.CSI.VolumeHandle == handle {
					return errAttached
				}
			}
		}
		if _, found := volumes[ptr.Deref(source.PersistentVolumeName, "")]; found {
			return errAttached
		}
	}
	// A completed pod can disappear before the kubelet releases its volume.
	nodes, err := a.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil || len(nodes.Items) == 0 || nodes.Continue != "" {
		return errors.New("kernel volume detach not confirmed")
	}
	for _, handle := range volumes {
		id := corev1.UniqueVolumeName("kubernetes.io/csi/" + a.target.driver + "^" + handle)
		for _, n := range nodes.Items {
			if slices.Contains(n.Status.VolumesInUse, id) {
				return errAttached
			}
			for _, v := range n.Status.VolumesAttached {
				if v.Name == id {
					return errAttached
				}
			}
		}
	}
	return ctx.Err()
}

// The exact private document stays with the protected caller. Only its
// digest and non-secret storage identities belong in the immutable receipt.
func configDigest(doc []byte) string { return fmt.Sprintf("%x", sha256.Sum256(doc)) }

func (a cloudInstall) receipt(r kernelReceipt, volume string, doc []byte) map[string]string {
	return map[string]string{
		"version": "1", "purpose": "disposable", "project_id": a.projectID, "pipeline_id": a.pipelineID,
		"cluster_uid": a.clusterUID, "owner_namespace_uid": a.ownerUID, "namespace": r.namespace, "namespace_uid": r.namespaceUID,
		"installation_id": r.installation, "claim_name": "data-kernel-0", "claim_uid": r.claimUID,
		"volume_name": volume, "volume_uid": r.volumeUID, "storage_class": a.class, "driver": r.driver,
		"handle": r.handle, "marker_uid": r.markerUID, "config_sha256": configDigest(doc),
	}
}

func (a cloudInstall) validReceipt(cm *corev1.ConfigMap, expected map[string]string) bool {
	return cm != nil && cm.Namespace == a.owner && cm.Name == cloudReceiptName && cm.UID != "" && cm.ResourceVersion != "" &&
		cm.DeletionTimestamp == nil && len(cm.OwnerReferences) == 0 && ptr.Deref(cm.Immutable, false) && len(cm.BinaryData) == 0 && maps.Equal(cm.Data, expected)
}

func (a cloudInstall) validFreshTarget() bool {
	for _, id := range []string{a.projectID, a.pipelineID} {
		n, err := strconv.ParseUint(id, 10, 64)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != id {
			return false
		}
	}
	return a.validTarget() && a.target.cluster != "" && validInstallationID(a.target.installation)
}

func (a cloudInstall) start(ctx context.Context, source []byte) ([]byte, string, error) {
	r := a.target
	if a.client == nil || !a.validFreshTarget() || a.fence == nil || a.retain == nil || a.bind == nil || a.initialize == nil || a.verify == nil ||
		r.claimUID != "" || r.receiptUID != "" || r.markerUID != "" || r.volumeUID != "" || r.handle != "" {
		return nil, "", errors.New("missing protected fresh installer input")
	}
	uc, kernel, err := a.unboundSource(source)
	if err != nil {
		return nil, "", err
	}
	current, err := a.claim(ctx)
	if err != nil {
		return nil, "", err
	}
	var doc []byte
	var volume string
	receipts := a.client.CoreV1().ConfigMaps(a.owner)
	i := kernelInstaller{client: a.client, bind: a.bind}
	i.owner = func() (kernelReceipt, error) {
		if current.receiptUID != "" {
			v, err := a.detached(ctx, current)
			if err != nil || v != volume {
				return kernelReceipt{}, errors.New("kernel storage changed")
			}
			cm, err := receipts.Get(ctx, cloudReceiptName, metav1.GetOptions{})
			if err != nil || !a.validReceipt(cm, a.receipt(current, volume, doc)) || string(cm.UID) != current.receiptUID {
				return kernelReceipt{}, errors.New("installation receipt changed")
			}
		}
		return current, a.check(ctx)
	}
	i.stage = func(ctx context.Context, bound kernelReceipt) ([]byte, error) {
		v, err := a.detached(ctx, bound)
		if err != nil {
			return nil, err
		}
		volume = v
		doc, err = bindKernel(uc, kernel, bound)
		return doc, err
	}
	i.record = func(ctx context.Context, bound kernelReceipt) (string, error) {
		v, err := a.detached(ctx, bound)
		if err != nil || v != volume {
			return "", errors.New("unexpected storage before receipt")
		}
		if err := a.check(ctx); err != nil {
			return "", err
		}
		expected := a.receipt(bound, v, doc)
		cm, err := receipts.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: cloudReceiptName, Namespace: a.owner},
			Immutable:  ptr.To(true), Data: maps.Clone(expected),
		}, metav1.CreateOptions{})
		if err != nil {
			return "", err
		}
		if !a.validReceipt(cm, expected) {
			return "", errors.New("installation receipt Create mismatch")
		}
		if err := a.check(ctx); err != nil {
			return "", err
		}
		if err := a.retain(ctx, string(cm.UID), expected["config_sha256"]); err != nil {
			return "", err
		}
		current = bound
		current.receiptUID = string(cm.UID)
		return current.receiptUID, nil
	}
	i.initialize = func(ctx context.Context, r kernelReceipt) error { return a.initialize(ctx, r, bytes.Clone(doc)) }
	i.verify = func(ctx context.Context, r kernelReceipt) ([]byte, error) { return a.verify(ctx, r, bytes.Clone(doc)) }
	if err := i.start(ctx, current); err != nil {
		return nil, "", err
	}
	if a.fleet != nil {
		if err := a.installBound(ctx, current, doc, i.owner); err != nil {
			return nil, "", err
		}
	}
	return doc, current.receiptUID, nil
}

// unboundSource accepts only a valid single-Kernel document for the target
// namespace and cluster that carries no installation binding yet.
func (a cloudInstall) unboundSource(source []byte) (*protoOperatorV1.UniConfig, map[string]any, error) {
	r := a.target
	uc, err := ParseUniConfig(source)
	if err != nil {
		return nil, nil, errors.New("invalid private installation document")
	}
	cfg, err := UniConfigOperator(uc)
	if err != nil || cfg.GetDeployment() == "" || deployment.PlatformNamespace(cfg) != r.namespace || cfg.GetTopology().GetKernelNodes() != 1 {
		return nil, nil, errors.New("unexpected installation deployment")
	}
	var kernel map[string]any
	if yaml.Unmarshal([]byte(uc.GetServices()["kernel"]), &kernel) != nil || kernel["cluster_id"] != r.cluster {
		return nil, nil, errors.New("expected unbound cluster configuration")
	}
	if _, found := kernel["installation"]; found || ValidateUniConfig(source) != nil {
		return nil, nil, errors.New("expected unbound valid private configuration")
	}
	return uc, kernel, nil
}

// bindKernel writes the installation binding into the Kernel service config.
func bindKernel(uc *protoOperatorV1.UniConfig, kernel map[string]any, bound kernelReceipt) ([]byte, error) {
	kernel["installation"] = SourceKernelInstallation{InstallationID: bound.installation, VolumeID: bound.volumeUID}
	data, err := yaml.Marshal(kernel)
	if err != nil {
		return nil, err
	}
	uc.Services["kernel"] = string(data)
	return protoOperatorV1.UniConfigToYAML(uc)
}
