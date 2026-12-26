// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/tacplus-dev/operator/pkg/helm"
	protoKernel "github.com/tacplus-dev/operator/tacplus/types/services/kernel"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chartutil"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/storage"
	helmdriver "helm.sh/helm/v3/pkg/storage/driver"
	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	metafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCloudInstall(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	want := fixtureReceipt()
	want.namespace = "tac-prod"
	doc := stagedInstallerFixture(t, want, "")
	uc, err := ParseUniConfig(doc)
	if err != nil {
		t.Fatal(err)
	}
	uc.Services["kernel"] = "cluster_id: " + want.cluster + "\n"
	source := mustUniConfigYAML(t, uc)
	for _, scenario := range []string{"restore-prepare-wrong-result", "restore-prepare-fence", "restore-prepare-after-record", "restore-prepare", "restore-prepare-fail", "restore-prepare-verify", "restore-prepare-alias", "restore-prepare-record", "restore-bind", "restore-foreign-claim", "restore-changed-uid", "restore-incomplete-claims", "restore-readonly", "restore-lost-fence", "ok", "refused-phase", "lost-phase", "lost-before-phase", "prior-history", "reverted-marker", "rejected-input", "edge-missing", "interrupted", "pods", "oversized-log", "lost-input", "wrong-input", "claim-replaced", "claim-lost", "no-retain", "lost-retain", "no-fence", "lost-fence", "foreign-owner", "tenant-owner", "reserved-owner", "foreign-cluster", "prebound", "existing-marker", "existing-receipt", "no-claim-uid", "retained", "attached", "in-use", "on-node", "skip-attach", "replaced-driver", "stale-receipt"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			ns := func(name, uid string) *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}}
			}
			mode := storagev1.VolumeBindingWaitForFirstConsumer
			reclaim := corev1.PersistentVolumeReclaimDelete
			class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "zonal", UID: "sc"}, Provisioner: want.driver, VolumeBindingMode: &mode, ReclaimPolicy: &reclaim}
			attached := scenario != "skip-attach"
			driver := &storagev1.CSIDriver{ObjectMeta: metav1.ObjectMeta{Name: want.driver, UID: "csi-id"}, Spec: storagev1.CSIDriverSpec{AttachRequired: &attached}}
			if scenario == "replaced-driver" {
				driver.UID = "replacement"
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}
			volume := corev1.UniqueVolumeName("kubernetes.io/csi/" + want.driver + "^" + want.handle)
			if scenario == "in-use" {
				node.Status.VolumesInUse = []corev1.UniqueVolumeName{volume}
			}
			if scenario == "on-node" {
				node.Status.VolumesAttached = []corev1.AttachedVolume{{Name: volume}}
			}
			restore := strings.HasPrefix(scenario, "restore-")
			if restore {
				policy := storagev1.FileFSGroupPolicy
				driver.Spec.FSGroupPolicy = &policy
			}
			cl := fake.NewClientset(driver, node, ns("kube-system", "physical"), ns("owner", "owner-id"), ns(want.namespace, want.namespaceUID), class)
			trusted := true
			a := cloudInstall{client: cl, clusterUID: "physical", owner: "owner", ownerUID: "owner-id", projectID: "1", pipelineID: "2", class: class.Name, classUID: "sc", driverUID: "csi-id", target: kernelReceipt{cluster: want.cluster, namespace: want.namespace, namespaceUID: want.namespaceUID, installation: want.installation, driver: want.driver},
				fence: func(context.Context) error {
					if !trusted {
						return errors.New("fence lost")
					}
					return nil
				}}
			var retainedUID, retainedDigest string
			interrupted := errors.New("initialization interrupted")
			a.retain = func(_ context.Context, uid, digest string) error {
				if uid != want.receiptUID || scenario == "lost-retain" {
					return errors.New("receipt pin not retained")
				}
				retainedUID, retainedDigest = uid, digest
				// The job's authority (cmd/fresh-install) relies on the receipt
				// carrying exactly these keys, all set, when Retain runs.
				live, err := cl.CoreV1().ConfigMaps("owner").Get(ctx, FreshReceiptName, metav1.GetOptions{})
				if err != nil || string(live.UID) != uid || len(live.Data) != len(FreshReceiptKeys()) || live.Data["config_sha256"] != digest {
					t.Fatalf("receipt at Retain does not match the authority's contract: %v", err)
				}
				for _, key := range FreshReceiptKeys() {
					if live.Data[key] == "" {
						t.Fatalf("receipt at Retain lacks %s", key)
					}
				}
				for key, value := range map[string]string{"version": "1", "purpose": "disposable", "project_id": a.projectID, "pipeline_id": a.pipelineID,
					"cluster_uid": a.clusterUID, "owner_namespace_uid": a.ownerUID, "namespace": want.namespace, "namespace_uid": want.namespaceUID,
					"installation_id": want.installation, "claim_name": "data-kernel-0", "storage_class": a.class, "driver": want.driver} {
					if live.Data[key] != value {
						t.Fatalf("receipt at Retain has %s=%q, want %q", key, live.Data[key], value)
					}
				}
				return nil
			}
			switch scenario {
			case "no-retain":
				a.retain = nil
			case "no-fence":
				a.fence = nil
			case "lost-fence":
				trusted = false
			case "tenant-owner", "reserved-owner":
				a.owner = want.namespace + "-00000011"
				if scenario == "reserved-owner" {
					a.owner = "default"
				}
				if err := cl.Tracker().Add(ns(a.owner, a.ownerUID)); err != nil {
					t.Fatal(err)
				}
			case "foreign-owner":
				a.ownerUID = "other"
			case "foreign-cluster":
				a.clusterUID = "other"
			case "existing-marker", "existing-receipt":
				name, namespace := "kernel-installation", want.namespace
				if scenario == "existing-receipt" {
					name, namespace = "kernel-installation-receipt", "owner"
				}
				if err := cl.Tracker().Add(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}); err != nil {
					t.Fatal(err)
				}
			}
			cl.PrependReactor("create", "persistentvolumeclaims", func(ac ktesting.Action) (bool, runtime.Object, error) {
				p := ac.(ktesting.CreateAction).GetObject().(*corev1.PersistentVolumeClaim)
				if scenario != "no-claim-uid" {
					p.UID = types.UID(want.claimUID)
				}

				return false, nil, nil
			})
			polls := 0
			cl.PrependReactor("get", "persistentvolumeclaims", func(ac ktesting.Action) (bool, runtime.Object, error) {
				obj, err := cl.Tracker().Get(ac.GetResource(), want.namespace, "data-kernel-0")
				if err != nil {
					return true, nil, err
				}
				p := obj.(*corev1.PersistentVolumeClaim)
				if p.Status.Phase == "" {
					polls++
					if scenario != "ok" || polls > 1 {
						p.Status.Phase = corev1.ClaimPending
					}
					if scenario == "claim-replaced" {
						p.UID = "other"
					}
					if scenario == "claim-lost" {
						p.Status.Phase = corev1.ClaimLost
					}
				} else if scenario == "pods" && p.Status.Phase == corev1.ClaimBound && polls > 0 {
					p.Status.Phase = corev1.ClaimPending
					polls = 0
				}
				return true, p, nil
			})
			cl.PrependReactor("create", "configmaps", func(ac ktesting.Action) (bool, runtime.Object, error) {
				m := ac.(ktesting.CreateAction).GetObject().(*corev1.ConfigMap)
				m.ResourceVersion = "1"
				m.UID = types.UID(want.markerUID)
				if m.Namespace == "owner" {
					m.UID = types.UID(want.receiptUID)
				}
				return false, nil, nil
			})
			a.bind = func(ctx context.Context, r kernelReceipt) error {
				pvc := cl.CoreV1().PersistentVolumeClaims(r.namespace)
				p, err := pvc.Get(ctx, "data-kernel-0", metav1.GetOptions{})
				if err != nil {
					return err
				}
				_, pv := installationBinding()
				pv.Spec.ClaimRef.Namespace = r.namespace
				pv.Spec.StorageClassName = a.class
				pv.Spec.PersistentVolumeReclaimPolicy = reclaim
				if scenario == "retained" {
					pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
				}
				pv.Annotations = map[string]string{"pv.kubernetes.io/provisioned-by": r.driver}
				pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: r.driver, VolumeHandle: want.handle}
				if err := cl.Tracker().Add(pv); err != nil {
					return err
				}
				if scenario == "attached" {
					att := &storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "busy"}}
					att.Spec.Source.PersistentVolumeName = &pv.Name
					if err := cl.Tracker().Add(att); err != nil {
						return err
					}
				}
				p.Spec.VolumeName = pv.Name
				p.Status.Phase = corev1.ClaimBound
				_, err = pvc.Update(ctx, p, metav1.UpdateOptions{})
				return err
			}
			initialized := false
			a.initialize = func(ctx context.Context, r kernelReceipt, b []byte) error {
				initialized = true
				if r != want || validateUniConfigForInstallation(b, true, &want) != nil {
					t.Fatal("wrong staged binding")
				}
				if scenario == "interrupted" {
					if retainedUID != want.receiptUID || retainedDigest != fmt.Sprintf("%x", sha256.Sum256(b)) {
						t.Fatal("missing protected pins before initialization")
					}
					return interrupted
				}
				if scenario == "stale-receipt" {
					cm := cl.CoreV1().ConfigMaps("owner")
					m, err := cm.Get(ctx, "kernel-installation-receipt", metav1.GetOptions{})
					if err != nil {
						return err
					}
					m.UID = "other"
					_, err = cm.Update(ctx, m, metav1.UpdateOptions{})
					return err
				}
				return nil
			}
			a.verify = func(context.Context, kernelReceipt, []byte) ([]byte, error) {
				return fmt.Appendf(nil, `{"installation_id":%q,"volume_id":%q}`, want.installation, want.volumeUID), nil
			}
			input := source
			if scenario == "prebound" {
				input = doc
			}
			if restore || scenario == "pods" || scenario == "oversized-log" || scenario == "lost-input" || scenario == "wrong-input" {
				// The fake log endpoint returns "fake logs". All three pods must run and
				// get cleaned up, but the marker must not advance on that output.
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				cl.PrependReactor("create", "secrets", func(ac ktesting.Action) (bool, runtime.Object, error) {
					s := ac.(ktesting.CreateAction).GetObject().(*corev1.Secret)
					cfg, err := protoKernel.ConfigFromBytes(s.Data["bootstrap.yaml"])
					if err != nil || cfg.GetDiskDir() != helm.KernelDataMount+"/kernel" {
						t.Fatal("offline bootstrap does not use serving disk directory")
					}
					s.UID = "temporary"
					if scenario == "lost-input" || scenario == "wrong-input" {
						if s.Name == "" {
							t.Fatal("lost response leaves unpredictable Secret name")
						}
						copy := s.DeepCopy()
						if scenario == "wrong-input" {
							copy.Data["marker.json"] = []byte("different")
						}
						if err := cl.Tracker().Add(copy); err != nil {
							t.Fatal(err)
						}
						return true, nil, context.DeadlineExceeded
					}
					return false, nil, nil
				})
				if scenario == "oversized-log" {
					cl.PrependReactor("get", "pods", func(ac ktesting.Action) (bool, runtime.Object, error) {
						if ac.GetSubresource() != "log" {
							return false, nil, nil
						}
						opts := ac.(ktesting.GenericAction).GetValue().(*corev1.PodLogOptions)
						if opts.LimitBytes == nil || *opts.LimitBytes != 64<<10 {
							t.Fatal("unbounded verifier request")
						}
						// Valid JSON followed by whitespace must not pass at the byte limit.
						raw := fmt.Appendf(nil, `{"installation_id":%q,"volume_id":%q}`, want.installation, want.volumeUID)
						return true, &runtime.Unknown{Raw: append(raw, bytes.Repeat([]byte(" "), 64<<10-len(raw))...)}, nil
					})
				}
				var phases []string
				helper := "operator@sha256:" + strings.Repeat("a", 64)
				preparing := strings.HasPrefix(scenario, "restore-prepare")
				cl.PrependReactor("create", "pods", func(ac ktesting.Action) (bool, runtime.Object, error) {
					p := ac.(ktesting.CreateAction).GetObject().(*corev1.Pod)
					p.Name = p.GenerateName + "abc"
					p.UID = types.UID(p.Name)
					phases = append(phases, p.GenerateName)
					p.Status.Phase = corev1.PodSucceeded
					p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "offline", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}}
					if preparing && len(phases) > 1 {
						write := len(phases) == 2
						c := p.Spec.Containers[0]
						mode := "verify"
						if write {
							mode = "create"
						}
						if len(p.Spec.Volumes) != 1 || len(c.VolumeMounts) != 1 || c.VolumeMounts[0].MountPath != helm.KernelDataMount || c.VolumeMounts[0].ReadOnly == write ||
							p.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly == write || p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "data-kernel-0" ||
							c.Image != helper || fmt.Sprint(c.Command) != "[/schematic-operator replacement-directory "+mode+"]" ||
							*p.Spec.SecurityContext.RunAsUser != 65532 || (p.Spec.SecurityContext.FSGroup != nil) != write || *p.Spec.AutomountServiceAccountToken {
							t.Fatal("unsafe replacement pod")
						}
						if scenario != "restore-prepare-wrong-result" || write {
							p.Status.ContainerStatuses[0].State.Terminated.Message = "replacement-directory " + mode
						}
						if write && scenario == "restore-prepare-fail" || !write && scenario == "restore-prepare-verify" {
							p.Status.Phase = corev1.PodFailed
						}
					}
					if len(phases) == 1 {
						if restore && (len(p.Spec.Containers[0].VolumeMounts) != 0 || len(p.Spec.Volumes) != 1 || p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "data-kernel-0") {
							t.Fatal("replacement binder must only reference the claim without mounting it")
						}
						claim, pv := installationBinding()
						pv.Spec.ClaimRef.Namespace = want.namespace
						pv.Spec.StorageClassName = a.class
						pv.Spec.PersistentVolumeReclaimPolicy = reclaim
						pv.Annotations = map[string]string{"pv.kubernetes.io/provisioned-by": want.driver}
						pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: want.driver, VolumeHandle: want.handle, ReadOnly: scenario == "restore-readonly"}
						if err := cl.Tracker().Add(pv); err != nil {
							t.Fatal(err)
						}
						if scenario == "restore-prepare-alias" {
							alias := pv.DeepCopy()
							alias.Name = "other"
							if err := cl.Tracker().Add(alias); err != nil {
								t.Fatal(err)
							}
						}
						claim.Annotations = map[string]string{"pv.kubernetes.io/bind-completed": "yes"}
						claim.Finalizers = []string{"kubernetes.io/pvc-protection"}
						claim.Namespace = want.namespace
						claim.Spec.StorageClassName = &a.class
						if err := cl.Tracker().Update(corev1.SchemeGroupVersion.WithResource("persistentvolumeclaims"), claim, want.namespace); err != nil {
							t.Fatal(err)
						}
					}
					return false, nil, nil
				})
				if restore {
					md := metafake.NewSimpleMetadataClient(metafake.NewTestScheme())
					md.PrependReactor("list", "*", func(ktesting.Action) (bool, runtime.Object, error) { return true, &metav1.List{}, nil })
					cl.PrependReactor("create", "selfsubjectaccessreviews", func(ac ktesting.Action) (bool, runtime.Object, error) {
						review := ac.(ktesting.CreateAction).GetObject().(*authv1.SelfSubjectAccessReview)
						review.Status.Allowed = true
						return true, review, nil
					})
					removed := 0
					cl.PrependReactor("list", "persistentvolumeclaims", func(ac ktesting.Action) (bool, runtime.Object, error) {
						if removed == 0 {
							return false, nil, nil
						}
						obj, err := cl.Tracker().List(ac.GetResource(), corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim"), ac.GetNamespace())
						if err != nil {
							t.Fatal(err)
						}
						list := obj.(*corev1.PersistentVolumeClaimList)
						switch scenario {
						case "restore-foreign-claim":
							list.Items = append(list.Items, corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: want.namespace, UID: "foreign"}})
						case "restore-changed-uid":
							list.Items[0].UID = "replacement"
						case "restore-incomplete-claims":
							list.Continue = "next"
						}
						return true, list, nil
					})
					cl.PrependReactor("delete", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
						removed++
						trusted = scenario != "restore-lost-fence" && !(scenario == "restore-prepare-fence" && removed == 3)
						return false, nil, nil
					})
					target := FreshFleetTarget{ProjectID: a.projectID, PipelineID: a.pipelineID, ClusterID: want.cluster, ClusterUID: a.clusterUID,
						Namespace: want.namespace, NamespaceUID: want.namespaceUID, OwnerNamespace: a.owner, OwnerNamespaceUID: a.ownerUID,
						StorageClass: a.class, StorageClassUID: a.classUID, Driver: want.driver, DriverUID: a.driverUID, InstallationID: want.installation}
					var got RestoreStage
					var err error
					recorded := false
					if preparing {
						err = PrepareRestoreReplacement(ctx, cl, md, source, target, helper, a.fence, func(stage RestoreStage) error {
							if stage != (RestoreStage{want.claimUID, want.volumeUID, want.handle}) || len(phases) != 3 || removed != 3 {
								t.Fatal("invalid handoff")
							}
							recorded = true
							trusted = scenario != "restore-prepare-after-record"
							if scenario == "restore-prepare-record" {
								return errors.New("retention failed")
							}
							return nil
						})
					} else {
						got, err = BindRestoreReplacement(ctx, cl, md, source, target, a.fence)
					}
					var writes []string
					for _, ac := range cl.Actions() {
						if ac.GetVerb() != "get" && ac.GetVerb() != "list" && ac.GetResource().Resource != "selfsubjectaccessreviews" {
							writes = append(writes, ac.GetVerb()+" "+ac.GetResource().Resource)
						}
					}
					if preparing {
						count := 3
						if scenario == "restore-prepare-alias" {
							count = 1
						}
						if scenario == "restore-prepare-fail" {
							count = 2
						}
						if len(phases) != count || fmt.Sprint(writes) != "[create persistentvolumeclaims"+strings.Repeat(" create pods delete pods", count)+"]" ||
							recorded != (scenario == "restore-prepare" || scenario == "restore-prepare-record" || scenario == "restore-prepare-after-record") || (err == nil) != (scenario == "restore-prepare") {
							t.Fatalf("phases %v writes %v recorded %v error %v", phases, writes, recorded, err)
						}
						return
					}
					if fmt.Sprint(phases) != "[kernel-bind-]" || fmt.Sprint(writes) != "[create persistentvolumeclaims create pods delete pods]" {
						t.Fatalf("unexpected phases %v writes %v: %v", phases, writes, err)
					}
					if scenario == "restore-bind" {
						if err != nil || got != (RestoreStage{want.claimUID, want.volumeUID, want.handle}) {
							t.Fatalf("unexpected replacement %+v: %v", got, err)
						}
					} else {
						reason := "cannot confirm sole replacement claim"
						switch scenario {
						case "restore-readonly":
							reason = "expected writable CSI storage for kernel"
						case "restore-lost-fence":
							reason = "fence lost"
						}
						if err == nil || err.Error() != reason || got != (RestoreStage{}) {
							t.Fatalf("expected %s, got %+v: %v", reason, got, err)
						}
					}
					return
				}
				_, _, err := a.run(ctx, source)
				if scenario == "lost-input" || scenario == "wrong-input" {
					if err == nil || len(phases) != 1 {
						t.Fatal("uncertain input must stop before initialization")
					}
					secrets, e := cl.CoreV1().Secrets(want.namespace).List(ctx, metav1.ListOptions{})
					if e != nil || len(secrets.Items) != map[string]int{"wrong-input": 1, "lost-input": 0}[scenario] {
						t.Fatal("incorrect ambiguous cleanup")
					}
					return
				}
				expected := "invalid stopped kernel verification output"
				if scenario == "oversized-log" {
					expected = "stopped kernel verification failed"
				}
				if err == nil || err.Error() != expected || fmt.Sprint(phases) != "[kernel-bind- kernel-initialize- kernel-verify-]" {
					t.Fatalf("unexpected result %v %v", phases, err)
				}
				if err := a.check(ctx); err != nil {
					t.Fatal(err)
				}
				secrets, err := cl.CoreV1().Secrets(want.namespace).List(ctx, metav1.ListOptions{})
				if err != nil || len(secrets.Items) != 0 {
					t.Fatal("leaked offline input")
				}
				return
			}
			cfg := &action.Configuration{Releases: storage.Init(helmdriver.NewMemory()), KubeClient: &kubefake.PrintingKubeClient{Out: io.Discard}, Log: func(string, ...interface{}) {}, Capabilities: chartutil.DefaultCapabilities}
			cl.PrependReactor("create", "secrets", func(ac ktesting.Action) (bool, runtime.Object, error) {
				obj := ac.(ktesting.CreateAction).GetObject().(*corev1.Secret)
				if scenario == "rejected-input" {
					return true, nil, errors.New("refused")
				}
				obj.UID = "fresh-input"
				return false, nil, nil
			})
			if scenario == "lost-before-phase" {
				cl.PrependReactor("get", "secrets", func(ktesting.Action) (bool, runtime.Object, error) { trusted = false; return false, nil, nil })
			}
			a.fleet = &fleetInstaller{cfg: cfg, reader: crfake.NewClientBuilder().Build()}
			switch scenario {
			case "prior-history":
				if err := cfg.Releases.Create(&release.Release{Name: "schematic", Namespace: want.namespace, Version: 35, Info: &release.Info{Status: release.StatusDeployed}}); err != nil {
					t.Fatal(err)
				}
			case "reverted-marker":
				cl.PrependReactor("update", "configmaps", func(ac ktesting.Action) (bool, runtime.Object, error) {
					// A successful CAS response without a matching persisted establishment.
					return true, ac.(ktesting.UpdateAction).GetObject(), nil
				})
			case "edge-missing":
				a.fleet.edgeUID = "retained"
			}
			transitioned := false
			a.beforeHelm = func(_ context.Context, uid, hash string) error {
				if !initialized || transitioned || uid == "" || uid != retainedUID || hash != retainedDigest {
					t.Fatal("incorrect admission handoff")
				}
				transitioned = true
				marker, err := cl.CoreV1().ConfigMaps(want.namespace).Get(ctx, "kernel-installation", metav1.GetOptions{})
				established, merr := EstablishedMarker(want.installation, want.volumeUID)
				if err != nil || merr != nil || len(marker.Data) != 1 || marker.Data["marker.json"] != established {
					t.Fatalf("marker at BeforeHelm does not match the authority's contract: %v", err)
				}
				if scenario == "refused-phase" {
					return errors.New("refused")
				}
				if scenario == "lost-phase" {
					trusted = false
				}
				return nil
			}
			bound, uid, err := a.start(ctx, input)
			if (scenario == "ok" || scenario == "refused-phase" || scenario == "lost-phase") && !transitioned {
				t.Fatal("missing admission transition")
			}
			if scenario != "ok" && scenario != "refused-phase" && scenario != "lost-phase" && scenario != "rejected-input" && transitioned {
				t.Fatal("admission attempted before prerequisites")
			}
			if scenario == "lost-before-phase" || scenario == "refused-phase" || scenario == "lost-phase" || scenario == "prior-history" || scenario == "rejected-input" || scenario == "reverted-marker" || scenario == "edge-missing" {
				if err == nil || !initialized || len(bound) != 0 || uid != "" {
					t.Fatalf("unsafe handoff %v", err)
				}
				secrets, err := cl.CoreV1().Secrets(want.namespace).List(ctx, metav1.ListOptions{})
				if err != nil || len(secrets.Items) != 0 {
					t.Fatal("wrote credentials on refusal")
				}
				rev, histErr := cfg.Releases.Last("schematic")
				if scenario == "prior-history" {
					if histErr != nil || rev.Version != 35 {
						t.Fatal("prior history changed")
					}
				} else if !errors.Is(histErr, helmdriver.ErrReleaseNotFound) {
					t.Fatal("unexpected release")
				}
				return
			}
			if scenario == "interrupted" {
				if !errors.Is(err, interrupted) || len(bound) != 0 || uid != "" {
					t.Fatalf("unexpected interrupted install result: %v", err)
				}
				receipt, err := cl.CoreV1().ConfigMaps(a.owner).Get(ctx, cloudReceiptName, metav1.GetOptions{})
				if err != nil || string(receipt.UID) != retainedUID || receipt.Data["config_sha256"] != retainedDigest {
					t.Fatal("protected pins do not match the issued receipt")
				}
				return
			}
			if scenario == "ok" {
				rev, histErr := cfg.Releases.Last("schematic")
				if histErr != nil || rev.Namespace != want.namespace || rev.Chart.Metadata.Annotations["tacplus.dev/ownership"] != "fleet-v1" {
					t.Fatalf("expected protected fleet-only installation: %v", histErr)
				}
				if got := fleetKernelConfig(t, rev.Config).GetTenantNamespaceDeployment(); got != "prod" {
					t.Fatalf("installed Kernel namespace deployment %q, want prod", got)
				}
				if err != nil || uid != want.receiptUID || !initialized || validateUniConfigForInstallation(bound, true, &want) != nil {
					t.Fatalf("install failed %v", err)
				}
				return
			}
			if err == nil || len(bound) != 0 || uid != "" || initialized != (scenario == "stale-receipt") {
				t.Fatalf("unsafe result: %v init=%t", err, initialized)
			}
			if scenario != "claim-lost" && scenario != "claim-replaced" && scenario != "lost-retain" && scenario != "in-use" && scenario != "on-node" && scenario != "attached" && scenario != "retained" && scenario != "no-claim-uid" && scenario != "stale-receipt" {
				for _, ac := range cl.Actions() {
					if ac.GetVerb() == "create" {
						t.Fatal("created before preflight")
					}
				}
			}
		})
	}
}

func TestCloudInstallPods(t *testing.T) {
	image := "registry/kernel@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, phase := range []string{"bind", "initialize", "verify"} {
		t.Run(phase, func(t *testing.T) {
			secret := "bound-copy"
			if phase == "bind" {
				secret = ""
			}
			p := installPod("fleet", phase, image, secret)
			want := corev1.Toleration{Key: "kubernetes.io/arch", Operator: corev1.TolerationOpEqual, Value: "arm64", Effect: corev1.TaintEffectNoSchedule}
			if len(p.Spec.Tolerations) != 1 || p.Spec.Tolerations[0] != want || len(p.Spec.NodeSelector) != 0 {
				t.Fatalf("expected only the fleet Arm toleration and no node selector, got %+v and %v", p.Spec.Tolerations, p.Spec.NodeSelector)
			}
			c := p.Spec.Containers[0]
			if p.Spec.RestartPolicy != corev1.RestartPolicyNever || p.Spec.AutomountServiceAccountToken == nil || *p.Spec.AutomountServiceAccountToken || len(p.Spec.Containers) != 1 || len(p.Spec.InitContainers) > 0 || c.Image != image || c.Command[0] != "java" {
				t.Fatal("unexpected offline pod")
			}
			write := phase == "initialize"
			claim := p.Spec.Volumes[0].PersistentVolumeClaim
			if claim.ClaimName != "data-kernel-0" || claim.ReadOnly == write || phase != "bind" && c.VolumeMounts[0].ReadOnly == write {
				t.Fatal("wrong storage access")
			}
			if write != (p.Spec.SecurityContext.FSGroup != nil) {
				t.Fatal("only initializer may change ownership")
			}
			if phase == "bind" {
				if len(c.VolumeMounts) != 0 || len(p.Spec.Volumes) != 1 || c.Command[1] != "-version" {
					t.Fatal("binder must not receive private data")
				}
				return
			}
			if c.VolumeMounts[0].MountPath != "/app/data" || p.Spec.Volumes[1].Secret.SecretName != secret || !c.VolumeMounts[1].ReadOnly {
				t.Fatal("missing read-only bootstrap and marker copy")
			}
			main := "com.github.tacplusdev.kernel.Main"
			if phase == "verify" {
				main = "com.github.tacplusdev.kernel.cluster.VerifyInstallation"
			}
			if c.Command[3] != main {
				t.Fatal("wrong entrypoint")
			}
		})
	}
}

func TestInstallFreshFleetRequiresPins(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	calls := 0
	target := FreshFleetTarget{ProjectID: "1", PipelineID: "2", ClusterID: "logical", ClusterUID: "physical", InstallationID: fixtureReceipt().installation,
		Namespace: "fleet", NamespaceUID: "ns", OwnerNamespace: "owner", OwnerNamespaceUID: "owner-id", StorageClass: "class", StorageClassUID: "sc", Driver: "driver", DriverUID: "driver-id"}
	auth := FreshFleetAuthority{
		Fence:      func(context.Context) error { calls++; return errors.New("no authority") },
		Retain:     func(context.Context, string, string) error { t.Fatal("retained"); return nil },
		BeforeHelm: func(context.Context, string, string) error { t.Fatal("transitioned"); return nil },
	}
	check := func(p FreshFleetTarget, a FreshFleetAuthority, want int) {
		t.Helper()
		calls = 0
		if doc, uid, err := InstallFreshFleet(ctx, &rest.Config{}, nil, p, a); err == nil || doc != nil || uid != "" || calls != want {
			t.Fatalf("unexpected authority check: %d", calls)
		}
	}
	check(target, auth, 1)
	for i := range 13 {
		p := target
		pins := []*string{&p.ProjectID, &p.PipelineID, &p.ClusterID, &p.ClusterUID, &p.InstallationID, &p.Namespace, &p.NamespaceUID, &p.OwnerNamespace, &p.OwnerNamespaceUID, &p.StorageClass, &p.StorageClassUID, &p.Driver, &p.DriverUID}
		*pins[i] = ""
		check(p, auth, 0)
	}

	for _, a := range []FreshFleetAuthority{{Retain: auth.Retain, BeforeHelm: auth.BeforeHelm}, {Fence: auth.Fence, Retain: auth.Retain}, {Fence: auth.Fence, BeforeHelm: auth.BeforeHelm}} {
		check(target, a, 0)
	}
}
