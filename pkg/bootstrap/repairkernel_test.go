// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package bootstrap

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/tacplus-dev/operator/pkg/helm"
	protoOperator "github.com/tacplus-dev/operator/tacplus/types/services/operator"
	"go.uber.org/zap"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/storage"
	"helm.sh/helm/v3/pkg/storage/driver"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Match the real entry point without sharing Cobra's global state across tests.
// Only this child process registers repair, using in-memory, owner-scoped clients.
func TestOfflineKernelRepairCommand(t *testing.T) {
	if os.Getenv("OPERATOR_TEST_REPAIR_CLI") != "1" {
		for _, flag := range []string{"offline", "--uni-config", "--home", "--dir", "-c"} {
			t.Run(flag, func(t *testing.T) {
				cmd := exec.Command(os.Args[0], "-test.run=^TestOfflineKernelRepairCommand$", "--", flag)
				cmd.Env = append(os.Environ(), "OPERATOR_TEST_REPAIR_CLI=1")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s: %v", out, err)
				}
			})
		}
		return
	}
	t.Setenv("SCHEMATIC_OPERATOR_DIR", t.TempDir()+"/absent")
	t.Setenv("KUBECONFIG", t.TempDir()+"/absent")
	rootCmd.SilenceErrors, rootCmd.SilenceUsage = true, true
	const ns = "tac-prod"
	old := "registry.invalid/kernel@sha256:" + strings.Repeat("a", 64)
	next := "registry.invalid/kernel@sha256:" + strings.Repeat("b", 64)
	cfg := &action.Configuration{Releases: storage.Init(driver.NewMemory()), KubeClient: &kubefake.PrintingKubeClient{Out: io.Discard}, Log: func(string, ...interface{}) {}, Capabilities: chartutil.DefaultCapabilities}
	charts, err := helm.New("3-0", "3.0", nil, nil, nil).ForFreshFleet().Generate(&protoOperator.Config{Deployment: "prod", Topology: &protoOperator.Topology{KernelNodes: 1, GatewayNodes: 1}}, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	var files []*loader.BufferedFile
	for k, b := range charts.Files {
		files = append(files, &loader.BufferedFile{Name: k, Data: b})
	}
	ch, err := loader.LoadFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	install := action.NewInstall(cfg)
	install.Namespace = ns
	install.ReleaseName = "schematic"
	first, err := install.Run(ch, map[string]interface{}{"kernel": map[string]interface{}{"image": old}})
	if err != nil {
		t.Fatal(err)
	}
	st := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "kernel", Namespace: ns, UID: "sts", Generation: 2, Annotations: map[string]string{"meta.helm.sh/release-name": "schematic", "meta.helm.sh/release-namespace": ns}},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1)), Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "kernel", Image: next}}}}},
		Status:     appsv1.StatefulSetStatus{ObservedGeneration: 2, UpdateRevision: "current"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kernel-0", Namespace: ns, UID: "pod", Labels: map[string]string{appsv1.ControllerRevisionHashLabelKey: "current"}, OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "kernel", UID: "sts", Controller: ptr.To(true)}}}}
	kube := fake.NewClientBuilder().WithObjects(st, pod).Build()
	calls := 0
	approved := false
	denied := errors.New("binding denied")
	verify := func(ctx context.Context, namespace string, rev int, current, target string) error {
		calls++
		if !approved || ctx.Err() != nil || namespace != ns || rev != 1 || current != old || target != next {
			return denied
		}
		return nil
	}
	run := func(args ...string) error {
		cmd := newKernelRepairCommand(cfg, kube, zap.NewNop(), ns, verify)
		rootCmd.AddCommand(cmd)
		defer rootCmd.RemoveCommand(cmd)
		rootCmd.SetArgs(append([]string{"repair-kernel"}, args...))
		defer rootCmd.SetArgs(nil)
		return Execute()
	}
	if os.Args[3] != "offline" {
		before := os.Getenv("HOME")
		err := run(os.Args[3], t.TempDir()+"/absent", "1", old, next)
		if err == nil || !strings.Contains(err.Error(), "repair does not accept config or home flags") || calls != 0 || os.Getenv("HOME") != before {
			t.Fatalf("inherited root input: %v, owner calls %d", err, calls)
		}
		return
	}
	for _, missing := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		check := verify
		if missing {
			check = nil
		} else {
			cancel()
		}
		cmd := newKernelRepairCommand(cfg, kube, zap.NewNop(), ns, check)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs([]string{"1", old, next})
		err := cmd.ExecuteContext(ctx)
		cancel()
		if err == nil || calls != 0 {
			t.Fatal("missing verifier or stopped command reached owner")
		}
	}
	for _, args := range [][]string{{"1", old, next, "--namespace=foreign"}, {"0", old, next}, {"1", old}, {"01", old, next}} {
		if run(args...) == nil || calls != 0 {
			t.Fatal("invalid arguments reached owner")
		}
	}
	if err := run("1", old, next); !errors.Is(err, denied) || calls != 1 {
		t.Fatalf("verification failure: %v", err)
	}
	approved = true
	if err := run("1", old, strings.ReplaceAll(next, "bbb", "ccc")); !errors.Is(err, denied) {
		t.Fatalf("unapproved replacement: %v", err)
	}
	got, err := cfg.Releases.Last("schematic")
	if err != nil || got.Version != 1 || got.Manifest != first.Manifest {
		t.Fatal("failure changed release")
	}
	for range 2 {
		if err := run("1", old, next); err != nil {
			t.Fatal(err)
		}
	}
	got, err = cfg.Releases.Last("schematic")
	if err != nil || got.Version != 2 || got.Manifest != strings.Replace(first.Manifest, old, next, 1) || calls != 4 {
		t.Fatal("unexpected recovery or retry")
	}
}
