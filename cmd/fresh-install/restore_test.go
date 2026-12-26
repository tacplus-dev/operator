// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	metafake "k8s.io/client-go/metadata/fake"
	kt "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/tacplus-dev/operator/pkg/bootstrap"
)

func TestPlannedRestore(t *testing.T) {
	for _, scenario := range []string{
		"full", "full-helper", "full-render", "full-record", "full-late-file", "full-late-record", "full-late-receipt", "full-late-source",
		"ok", "wrong-job", "unprotected", "unknown", "receipt", "record", "input", "marker", "owner-uid", "driver", "missing",
		"writable-old", "writable-backup", "writable-latest", "writable-observed", "rebound", "changed",
		"duplicate", "alias", "other-pv", "pod", "controller", "denied", "attached", "replacement", "in-use", "node-attached", "partial", "no-nodes", "inventory-error",
		"stale-receipt", "wrong-class", "clone", "block", "bad-handle", "late-record", "late-input",
		"late-claim", "inline", "partial-pvs", "partial-pods", "partial-attachments", "wrong-stage-driver", "extra-stage", "stage-block",
	} {
		t.Run(scenario, func(t *testing.T) {
			p := testPins(t)
			receipt, marker, claim, pv := established(p)
			pv.Annotations = map[string]string{"pv.kubernetes.io/provisioned-by": p.Driver}
			plan := bootstrap.KernelRestore{Target: p.target(), ReceiptUID: receiptUID, ClaimUID: claimUID, MarkerUID: markerUID, VolumeUID: volumeUID, Handle: pv.Spec.CSI.VolumeHandle,
				Manifest: [32]byte{1}, Targets: [32]byte{2}, Image: approvedImage, Secret: "restore-input", SecretUID: p.SourceSecret.UID, MarkerVersion: "17", Stopped: "old", Copy: "backup", Pinned: "latest", Measured: "observed", MaxBytes: 12345}
			marker.ResourceVersion = plan.MarkerVersion
			marker.Data["marker.json"] = fmt.Sprintf(`{"version":1,"phase":"restoring","installation_id":"%s","volume_id":"%s","manifest_sha256":"%x","targets_sha256":"%x"}`, p.InstallationID, volumeUID, plan.Manifest, plan.Targets)
			input := &core.Secret{ObjectMeta: meta.ObjectMeta{Name: plan.Secret, Namespace: p.Namespace, UID: types.UID(plan.SecretUID)}, Immutable: ptr.To(true), Data: map[string][]byte{"bootstrap.yaml": []byte("test"), "marker.json": []byte(marker.Data["marker.json"])}}
			if scenario == "input" {
				input.Data["bootstrap.yaml"] = []byte("changed")
			}
			if scenario == "receipt" {
				receipt.Data["handle"] = "changed"
			}
			switch scenario {
			case "stale-receipt":
				receipt.Data["volume_name"] = "other"
			case "wrong-class":
				claim.Spec.StorageClassName = ptr.To("other")
			case "clone":
				claim.Spec.DataSource = &core.TypedLocalObjectReference{Name: "old"}
			case "block":
				claim.Spec.VolumeMode = ptr.To(core.PersistentVolumeBlock)
			case "bad-handle":
				pv.Spec.CSI.VolumeHandle = "other"
			}
			ns := func(name, uid string) *core.Namespace {
				return &core.Namespace{ObjectMeta: meta.ObjectMeta{Name: name, UID: types.UID(uid)}, Status: core.NamespaceStatus{Phase: core.NamespaceActive}}
			}
			cl := fake.NewClientset(receipt, marker, claim, pv, input, ns("kube-system", p.KubeSystemUID), ns(p.Namespace, p.NamespaceUID), ns(p.OwnerNamespace, p.OwnerNamespaceUID),
				&core.Node{ObjectMeta: meta.ObjectMeta{Name: "node"}},
				&storage.StorageClass{ObjectMeta: meta.ObjectMeta{Name: p.StorageClass, UID: types.UID(p.StorageClassUID)}, Provisioner: p.Driver, VolumeBindingMode: ptr.To(storage.VolumeBindingWaitForFirstConsumer), ReclaimPolicy: ptr.To(core.PersistentVolumeReclaimDelete)},
				&storage.CSIDriver{ObjectMeta: meta.ObjectMeta{Name: p.Driver, UID: types.UID(p.DriverUID)}, Spec: storage.CSIDriverSpec{AttachRequired: ptr.To(true)}})
			store := &memStore{}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if scenario != "record" && scenario != "full-record" {
				if err := p.retention(store).Retain(ctx, receiptUID, docSHA); err != nil {
					t.Fatal(err)
				}
			}
			md := metafake.NewSimpleMetadataClient(metafake.NewTestScheme())
			md.PrependReactor("list", "*", func(a kt.Action) (bool, runtime.Object, error) {
				if a.GetNamespace() != p.Namespace {
					t.Fatal("wrong inventory scope")
				}
				if scenario == "controller" && a.GetResource().Resource == "statefulsets" {
					return true, &meta.List{Items: []runtime.RawExtension{{Object: &meta.PartialObjectMetadata{ObjectMeta: meta.ObjectMeta{Name: "kernel"}}}}}, nil
				}
				if scenario == "denied" && a.GetResource().Resource == "cronjobs" {
					return true, nil, errors.New("private detail")
				}
				return true, &meta.List{}, nil
			})
			pins := restorePins{ProjectID: "200", PipelineID: "300", JobID: "400", DeadlineSeconds: 300, Plan: plan, ReceiptPrefix: p.ReceiptPrefix, ConfigSHA256: docSHA, BootstrapSHA256: docSHA}
			pins.Stages = map[string]bootstrap.RestoreStage{}
			add := func(obj runtime.Object) {
				if err := cl.Tracker().Add(obj); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{plan.Stopped, plan.Copy, plan.Pinned, plan.Measured} {
				c, v := claim.DeepCopy(), pv.DeepCopy()
				c.Spec.DataSource = nil
				c.Spec.VolumeMode = nil
				c.Spec.StorageClassName = ptr.To(p.StorageClass)
				c.Name, c.UID, c.Spec.VolumeName = name, types.UID("claim-"+name), "pv-"+name
				v.Name, v.UID = c.Spec.VolumeName, types.UID("volume-"+name)
				v.Spec.ClaimRef.Name, v.Spec.ClaimRef.UID = name, c.UID
				v.Spec.CSI.ReadOnly, v.Spec.CSI.VolumeHandle = true, "disk-"+name
				if scenario == "alias" && name == plan.Copy {
					v.Spec.CSI.VolumeHandle = plan.Handle
				}
				pins.Stages[name] = bootstrap.RestoreStage{ClaimUID: string(c.UID), VolumeUID: string(v.UID), Handle: v.Spec.CSI.VolumeHandle}
				if scenario == "writable-"+name {
					v.Spec.CSI.ReadOnly = false
				}
				if scenario == "wrong-stage-driver" && name == plan.Copy {
					v.Spec.CSI.Driver = "foreign"
				}
				if scenario == "stage-block" && name == plan.Stopped {
					c.Spec.VolumeMode = ptr.To(core.PersistentVolumeBlock)
				}
				if scenario == "rebound" && name == plan.Pinned {
					v.Spec.ClaimRef.UID = "changed"
				}
				if scenario == "changed" && name == plan.Measured {
					v.UID = "changed"
				}
				if scenario == "missing" && name == plan.Copy {
					continue
				}
				add(c)
				add(v)
			}
			switch scenario {
			case "no-nodes":
				cl.PrependReactor("list", "nodes", func(kt.Action) (bool, runtime.Object, error) { return true, &core.NodeList{}, nil })
			case "inventory-error":
				cl.PrependReactor("list", "volumeattachments", func(kt.Action) (bool, runtime.Object, error) { return true, nil, errors.New("private detail") })
			case "extra-stage":
				pins.Stages["unexpected"] = pins.Stages[plan.Copy]
			case "inline":
				add(&storage.VolumeAttachment{ObjectMeta: meta.ObjectMeta{Name: "inline"}, Spec: storage.VolumeAttachmentSpec{Source: storage.VolumeAttachmentSource{InlineVolumeSpec: &pv.Spec}}})
			case "partial-pvs":
				cl.PrependReactor("list", "persistentvolumes", func(kt.Action) (bool, runtime.Object, error) {
					return true, &core.PersistentVolumeList{ListMeta: meta.ListMeta{Continue: "more"}}, nil
				})
			case "partial-pods":
				cl.PrependReactor("list", "pods", func(kt.Action) (bool, runtime.Object, error) {
					return true, &core.PodList{ListMeta: meta.ListMeta{Continue: "more"}}, nil
				})
			case "partial-attachments":
				cl.PrependReactor("list", "volumeattachments", func(kt.Action) (bool, runtime.Object, error) {
					return true, &storage.VolumeAttachmentList{ListMeta: meta.ListMeta{Continue: "more"}}, nil
				})
			case "late-record", "late-input", "late-claim":
				cl.PrependReactor("list", "nodes", func(kt.Action) (bool, runtime.Object, error) {
					if scenario == "late-claim" {
						claim.Status.Phase = core.ClaimLost
						if err := cl.Tracker().Update(core.SchemeGroupVersion.WithResource("persistentvolumeclaims"), claim, p.Namespace); err != nil {
							t.Fatal(err)
						}
					} else if scenario == "late-record" {
						clear(store.objects)
					} else {
						input.Data["bootstrap.yaml"] = []byte("changed")
						if err := cl.Tracker().Update(core.SchemeGroupVersion.WithResource("secrets"), input, p.Namespace); err != nil {
							t.Fatal(err)
						}
					}
					return false, nil, nil
				})
			case "pod":
				add(&core.Pod{ObjectMeta: meta.ObjectMeta{Name: "pending", Namespace: p.Namespace}})
			case "attached", "replacement":
				name := "pv-old"
				if scenario == "replacement" {
					name = pv.Name
				}
				add(&storage.VolumeAttachment{ObjectMeta: meta.ObjectMeta{Name: "attachment"}, Spec: storage.VolumeAttachmentSpec{Source: storage.VolumeAttachmentSource{PersistentVolumeName: &name}}})
			case "in-use", "node-attached":
				n := &core.Node{ObjectMeta: meta.ObjectMeta{Name: "second"}}
				id := core.UniqueVolumeName("kubernetes.io/csi/" + p.Driver + "^disk-observed")
				if scenario == "in-use" {
					n.Status.VolumesInUse = []core.UniqueVolumeName{id}
				} else {
					n.Status.VolumesAttached = []core.AttachedVolume{{Name: id}}
				}
				add(n)
			case "partial":
				cl.PrependReactor("list", "nodes", func(kt.Action) (bool, runtime.Object, error) {
					return true, &core.NodeList{ListMeta: meta.ListMeta{Continue: "more"}, Items: []core.Node{{}}}, nil
				})
			case "other-pv":
				v := pv.DeepCopy()
				v.Name = "other"
				v.UID = "other"
				v.Spec.CSI.VolumeHandle = "disk-old"
				add(v)
			case "owner-uid":
				pins.Plan.Target.OwnerNamespaceUID = "changed"
				receipt.Data["owner_namespace_uid"] = "changed"
				if err := cl.Tracker().Update(core.SchemeGroupVersion.WithResource("configmaps"), receipt, p.OwnerNamespace); err != nil {
					t.Fatal(err)
				}
			case "marker":
				pins.Plan.Manifest[0]++
			case "duplicate":
				pins.Plan.Copy = plan.Stopped
			case "driver":
				pins.Plan.Target.DriverUID = "changed"
			}
			raw, err := json.Marshal(pins)
			if err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"CI_PROJECT_ID": "200", "CI_PIPELINE_ID": "300", "CI_JOB_ID": "400"}
			if scenario == "wrong-job" {
				env["CI_JOB_ID"] = "401"
			}
			if scenario == "unprotected" {
				env["CI_COMMIT_REF_PROTECTED"] = "false"
			}
			if scenario == "unknown" {
				raw = append([]byte(`{"excluded":true,`), raw[1:]...)
			}
			path := filepath.Join(t.TempDir(), "pins.json")
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			connections := 0
			d := deps{connect: func(ctx context.Context, _ string) (*clients, func(), error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("unbounded")
				}
				connections++
				return &clients{kube: cl, meta: md, store: store}, func() {}, nil
			}}
			var out, errout bytes.Buffer
			args := []string{"restore-check", path}
			rendered := false
			if strings.HasPrefix(scenario, "full") {
				src := newHarness(t).secret
				src.Data[bootstrap.UniConfigSecretKey] = []byte("test")
				add(src)
				helper := "operator@sha256:" + strings.Repeat("a", 64)
				a := newAuthority(p, cl, p.retention(store), &out)
				if err := a.retainReplacement(ctx, bootstrap.RestoreStage{ClaimUID: claimUID, VolumeUID: volumeUID, Handle: plan.Handle}, helper); err != nil {
					t.Fatal(err)
				}
				cl.ClearActions()
				write := func(data string) string {
					file := filepath.Join(t.TempDir(), "input")
					if err := os.WriteFile(file, []byte(data), 0600); err != nil {
						t.Fatal(err)
					}
					return file
				}
				if scenario == "full-helper" {
					helper = approvedImage
				}
				measured := write(fmt.Sprintf("%x", plan.Targets))
				args = []string{"restore-check", write(validPins), path, helper, write(fmt.Sprintf("%x\n", plan.Manifest)), measured}
				d.checkRestoreSource = func(source []byte, got bootstrap.KernelRestore, config, digest string) error {
					rendered = true
					if string(source) != "test" || got != plan || config != docSHA || digest != docSHA {
						t.Fatal("wrong render inputs")
					}
					if scenario == "full-render" {
						return errors.New("private detail")
					}
					return nil
				}
				cl.PrependReactor("list", "nodes", func(kt.Action) (bool, runtime.Object, error) {
					switch scenario {
					case "full-late-file":
						if err := os.WriteFile(measured, []byte("changed"), 0600); err != nil {
							t.Fatal(err)
						}
					case "full-late-record":
						o, err := p.retention(store).Location()
						if err != nil {
							t.Fatal(err)
						}
						delete(store.objects, o)
					case "full-late-receipt":
						receipt.Data["marker_uid"] = "changed"
						if err := cl.Tracker().Update(core.SchemeGroupVersion.WithResource("configmaps"), receipt, p.OwnerNamespace); err != nil {
							t.Fatal(err)
						}
					case "full-late-source":
						src.ResourceVersion = "changed"
						if err := cl.Tracker().Update(core.SchemeGroupVersion.WithResource("secrets"), src, p.Namespace); err != nil {
							t.Fatal(err)
						}
					}
					return false, nil, nil
				})
			}
			before := store.writes
			code := run(args, jobEnv(env), &out, &errout, d)
			if strings.HasPrefix(scenario, "full") && rendered != (scenario != "full-helper") {
				t.Fatalf("unexpected render call: %v %s", rendered, errout.String())
			}
			if scenario == "full-record" && len(md.Actions()) != 0 {
				t.Fatal("inventory ran without retained receipt")
			}
			if scenario == "full" && !strings.Contains(out.String(), "preparation verified") {
				t.Fatal("extended check did not identify its scope")
			}
			if scenario == "ok" || scenario == "full" {
				if code != 0 || !strings.Contains(out.String(), "no restore authorized") {
					t.Fatalf("check failed %d %s %s", code, out.String(), errout.String())
				}
			} else if code != 1 || strings.Contains(out.String(), "PASS") || strings.Contains(out.String()+errout.String(), "private detail") {
				t.Fatalf("unexpected check result %d %s %s", code, out.String(), errout.String())
			}
			switch scenario {
			case "wrong-job", "unprotected", "unknown":
				if connections != 0 {
					t.Fatal("connected before validation")
				}
			}
			for _, a := range append(cl.Actions(), md.Actions()...) {
				if a.GetVerb() != "list" && a.GetVerb() != "get" {
					t.Fatalf("unexpected write %v", a)
				}
			}
			if store.writes != before {
				t.Fatal("wrote retention record")
			}
		})
	}
}
