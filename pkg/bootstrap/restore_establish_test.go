// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"fmt"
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
)

func TestEstablishRestore(t *testing.T) {
	withTenantOwnedRegistry(t, "tenantecho", "mailbox")
	r := fixtureReceipt()
	r.namespace = "tac-prod"
	uc, err := ParseUniConfig(stagedInstallerFixture(t, r, ""))
	if err != nil {
		t.Fatal(err)
	}
	uc.Services["kernel"] = "cluster_id: " + r.cluster + "\n"
	// Persist the fixture's generated TLS material before independently rendering the pins.
	dir := t.TempDir() + "/source"
	if err := ExpandUniConfig(uc, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildDeployConfigs(dir); err != nil {
		t.Fatal(err)
	}
	uc, err = AssembleUniConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	source := mustUniConfigYAML(t, uc)
	target := FreshFleetTarget{ProjectID: "1", PipelineID: "2", ClusterID: r.cluster, ClusterUID: "physical", Namespace: r.namespace, NamespaceUID: r.namespaceUID, OwnerNamespace: "owner", OwnerNamespaceUID: "owner-id", StorageClass: "zonal", StorageClassUID: "sc", Driver: r.driver, DriverUID: "csi", InstallationID: r.installation}
	a := target.install()
	image, err := a.configureBinder(source)
	if err != nil {
		t.Fatal(err)
	}
	u, k, err := a.unboundSource(source)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := bindKernel(u, k, r)
	if err != nil {
		t.Fatal(err)
	}
	boot, err := offlineBootstrap(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []string{"ok", "config", "bootstrap", "existing", "staged", "disk", "marker", "fence", "receipt", "retain", "secret", "late"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			ns := func(name, uid string) *core.Namespace {
				return &core.Namespace{ObjectMeta: meta.ObjectMeta{Name: name, UID: types.UID(uid)}, Status: core.NamespaceStatus{Phase: core.NamespaceActive}}
			}
			cl := fake.NewClientset(ns("kube-system", "physical"), ns("owner", "owner-id"), ns(r.namespace, r.namespaceUID), &core.Node{ObjectMeta: meta.ObjectMeta{Name: "node"}},
				&storage.StorageClass{ObjectMeta: meta.ObjectMeta{Name: a.class, UID: "sc"}, Provisioner: r.driver, VolumeBindingMode: ptr.To(storage.VolumeBindingWaitForFirstConsumer), ReclaimPolicy: ptr.To(core.PersistentVolumeReclaimDelete)},
				&storage.CSIDriver{ObjectMeta: meta.ObjectMeta{Name: r.driver, UID: "csi"}, Spec: storage.CSIDriverSpec{AttachRequired: ptr.To(true)}})
			md := metafake.NewSimpleMetadataClient(metafake.NewTestScheme())
			md.PrependReactor("list", "*", func(kt.Action) (bool, runtime.Object, error) { return true, &meta.List{}, nil })
			p := KernelRestore{Target: target, ClaimUID: r.claimUID, VolumeUID: r.volumeUID, Handle: r.handle, Manifest: [32]byte{1}, Targets: [32]byte{2}, Image: image, Secret: "input", Stopped: "old", Copy: "backup", Pinned: "latest", Measured: "observed", MaxBytes: 123}
			stages := map[string]RestoreStage{}
			add := func(o runtime.Object) {
				if err := cl.Tracker().Add(o); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"data-kernel-0", "old", "backup", "latest", "observed"} {
				c, v := installationBinding()
				c.Namespace = r.namespace
				c.Spec.StorageClassName = &a.class
				v.Spec.StorageClassName = a.class
				v.Spec.PersistentVolumeReclaimPolicy = core.PersistentVolumeReclaimDelete
				v.Annotations = map[string]string{"pv.kubernetes.io/provisioned-by": r.driver}
				v.Spec.ClaimRef.Namespace = r.namespace
				v.Spec.CSI = &core.CSIPersistentVolumeSource{Driver: r.driver, VolumeHandle: r.handle}
				if name != "data-kernel-0" {
					c.Name, c.UID, c.Spec.VolumeName = name, types.UID("c-"+name), "pv-"+name
					v.Name, v.UID = c.Spec.VolumeName, types.UID("v-"+name)
					v.Spec.ClaimRef.Name, v.Spec.ClaimRef.UID = name, c.UID
					v.Spec.CSI.VolumeHandle, v.Spec.CSI.ReadOnly = "disk-"+name, true
					stages[name] = RestoreStage{string(c.UID), string(v.UID), v.Spec.CSI.VolumeHandle}
					if tc == "staged" && name == "observed" {
						v.Spec.CSI.ReadOnly = false
					}
				} else if tc == "disk" {
					v.Spec.CSI.VolumeHandle = "changed"
				}
				add(c)
				add(v)
			}
			if tc == "existing" {
				add(&core.Secret{ObjectMeta: meta.ObjectMeta{Name: p.Secret, Namespace: r.namespace}})
			}
			var writes []string
			cl.PrependReactor("create", "*", func(ac kt.Action) (bool, runtime.Object, error) {
				switch obj := ac.(kt.CreateAction).GetObject().(type) {
				case *core.ConfigMap:
					writes = append(writes, obj.Name)
					obj.ResourceVersion = "17"
					obj.UID = types.UID(r.markerUID)
					if obj.Namespace == "owner" {
						obj.UID = types.UID(r.receiptUID)
						if tc == "receipt" {
							obj.Data["handle"] = "changed"
						}
					} else if tc == "marker" {
						obj.UID = ""
					}
				case *core.Secret:
					writes = append(writes, obj.Name)
					obj.UID = "input-id"
					if tc == "secret" {
						obj.Immutable = nil
					}
				default:
					t.Fatal("unexpected write")
				}
				return false, nil, nil
			})
			fence := func(context.Context) error {
				if tc == "fence" && len(writes) > 0 || tc == "late" && len(writes) == 4 {
					return errors.New("lost")
				}
				return nil
			}
			retain := func(_ context.Context, uid, digest string) error {
				writes = append(writes, "retain")
				if uid != r.receiptUID || digest != configDigest(doc) {
					t.Fatal("wrong retention")
				}
				if tc == "retain" {
					return errors.New("lost")
				}
				return nil
			}
			config, digest := configDigest(doc), configDigest(boot)
			if tc == "config" {
				config = "wrong"
			}
			if tc == "bootstrap" {
				digest = "wrong"
			}
			if tc == "config" || tc == "bootstrap" {
				if err := CheckKernelRestoreSource(source, p, config, digest); err == nil {
					t.Fatal("accepted incorrect digest")
				}
			}
			got, err := EstablishKernelRestore(ctx, cl, md, source, p, stages, config, digest, fence, retain)
			n := map[string]int{"ok": 4, "marker": 1, "fence": 1, "receipt": 2, "retain": 3, "secret": 4, "late": 4}[tc]
			expected := []string{"kernel-installation", FreshReceiptName, "retain", "input"}
			if fmt.Sprint(writes) != fmt.Sprint(expected[:n]) || (err == nil) != (tc == "ok") {
				t.Fatalf("writes %v error %v", writes, err)
			}
			if tc == "ok" {
				p.ReceiptUID, p.MarkerUID, p.MarkerVersion, p.SecretUID = r.receiptUID, r.markerUID, "17", "input-id"
				if got != p {
					t.Fatal("incorrect handoff")
				}
				if err := CheckKernelRestoreSource(source, got, config, digest); err != nil {
					t.Fatal(err)
				}
				other := got
				other.Image = "other/" + image
				if CheckKernelRestoreSource(source, other, config, digest) == nil {
					t.Fatal("accepted different Kernel image")
				}
				if err := CheckKernelRestoreStorage(ctx, cl, md, got, stages, digest); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
