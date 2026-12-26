// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/metadata"
	metafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/tacplus-dev/operator/pkg/bootstrap"
)

const (
	sourceSentinel   = "SOURCE-SECRET-BYTES-7f3a"
	documentSentinel = "BOUND-DOCUMENT-BYTES-91cd"
	sourceUID        = "3d8f2e77-5f20-4c5b-9c73-2b5f3e9d1f43"
)

type harness struct {
	kube    *fake.Clientset
	meta    *metafake.FakeMetadataClient
	store   *memStore
	secret  *corev1.Secret
	pins    string
	check   func(context.Context, kubernetes.Interface, metadata.Interface, client.Reader, []byte, bootstrap.FreshFleetTarget) error
	install func(context.Context, *rest.Config, []byte, bootstrap.FreshFleetTarget, bootstrap.FreshFleetAuthority) ([]byte, string, error)
	checks  int
	env     map[string]string
}

func newHarness(t *testing.T) *harness {
	source := []byte("version: 1\nsecrets: " + sourceSentinel + "\n")
	h := &harness{store: &memStore{}}
	h.secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "uni-config", Namespace: "tac-seatrials", UID: sourceUID, ResourceVersion: "123456789"},
		Immutable: ptr.To(true), Type: corev1.SecretTypeOpaque, Data: map[string][]byte{bootstrap.UniConfigSecretKey: source}}
	h.pins = strings.Replace(validPins, "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", fmt.Sprintf("%x", sha256.Sum256(source)), 1)
	h.check = func(context.Context, kubernetes.Interface, metadata.Interface, client.Reader, []byte, bootstrap.FreshFleetTarget) error {
		h.checks++
		return nil
	}
	h.install = func(_ context.Context, _ *rest.Config, src []byte, _ bootstrap.FreshFleetTarget, _ bootstrap.FreshFleetAuthority) ([]byte, string, error) {
		t.Fatal("install called")
		return nil, "", nil
	}
	return h
}

func (h *harness) run(t *testing.T, mode string, extra ...string) (int, string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pins.json")
	if err := os.WriteFile(path, []byte(h.pins), 0o600); err != nil {
		t.Fatal(err)
	}
	h.kube = fake.NewClientset(h.secret)
	h.meta = metafake.NewSimpleMetadataClient(metafake.NewTestScheme())
	h.meta.PrependReactor("list", "*", func(ktesting.Action) (bool, runtime.Object, error) { return true, &metav1.List{}, nil })
	d := deps{
		connect: func(_ context.Context, kubeconfig string) (*clients, func(), error) {
			if kubeconfig != "/protected/kubeconfig" {
				return nil, nil, errors.New("unexpected kubeconfig")
			}
			return &clients{config: &rest.Config{}, kube: h.kube, meta: h.meta, reader: crfake.NewClientBuilder().Build(), store: h.store}, func() {}, nil
		},
		check: h.check, install: h.install,
	}
	var stdout, stderr bytes.Buffer
	env := map[string]string{"KUBECONFIG": "/protected/kubeconfig"}
	for k, v := range h.env {
		env[k] = v
	}
	code := run(append([]string{mode, path}, extra...), jobEnv(env), &stdout, &stderr, d)
	for _, out := range []string{stdout.String(), stderr.String()} {
		if strings.Contains(out, sourceSentinel) || strings.Contains(out, documentSentinel) {
			t.Fatalf("document bytes reached the job log:\n%s", out)
		}
	}
	return code, stdout.String(), stderr.String()
}

func (h *harness) onlyReads(t *testing.T) {
	t.Helper()
	for _, ac := range append(h.kube.Actions(), h.meta.Actions()...) {
		if ac.GetVerb() != "get" && ac.GetVerb() != "list" {
			t.Fatalf("check sent %s %s", ac.GetVerb(), ac.GetResource().Resource)
		}
	}
	if h.store.writes != 0 {
		t.Fatal("check wrote an installation record")
	}
}

func TestCheckModeOnlyReads(t *testing.T) {
	h := newHarness(t)
	code, stdout, stderr := h.run(t, "check")
	if code != 0 || h.checks != 1 || !strings.Contains(stdout, "PASS source secret uid="+sourceUID) || !strings.Contains(stdout, "PASS check") || stderr != "" {
		t.Fatalf("check failed: %d\n%s\n%s", code, stdout, stderr)
	}
	h.onlyReads(t)

	// The real pre-run against a namespace it refuses still sends no writes,
	// and its diagnostics never quote the document.
	h = newHarness(t)
	h.check = bootstrap.CheckFreshFleet
	if code, _, stderr := h.run(t, "check"); code != 1 || !strings.Contains(stderr, "FAIL check") {
		t.Fatalf("unexpected check result %d: %s", code, stderr)
	}
	h.onlyReads(t)
}

func TestInstallNeverPrintsDocument(t *testing.T) {
	for _, scenario := range []string{"ok", "refused", "check-refused", "unauthorized", "other-receipt"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t)
			doc := []byte("kernel: " + documentSentinel + "\n")
			want := fmt.Sprintf("PASS install receipt_uid=%s config_sha256=%x", receiptUID, sha256.Sum256(doc))
			installs := 0
			h.install = func(ctx context.Context, cfg *rest.Config, src []byte, target bootstrap.FreshFleetTarget, auth bootstrap.FreshFleetAuthority) ([]byte, string, error) {
				installs++
				if _, ok := ctx.Deadline(); !ok || cfg == nil || !bytes.Equal(src, h.secret.Data[bootstrap.UniConfigSecretKey]) ||
					target != testPins(t).target() || auth.Fence == nil || auth.Retain == nil || auth.BeforeHelm == nil {
					t.Fatal("install called without its pins and authority")
				}
				if scenario == "refused" {
					return nil, "", errors.New("fresh fleet installation unconfirmed; keep traffic fenced")
				}
				if scenario == "unauthorized" {
					return doc, receiptUID, nil
				}
				digest := fmt.Sprintf("%x", sha256.Sum256(doc))
				receipt, marker, claim, pv := established(testPins(t))
				receipt.Data["config_sha256"] = digest
				for _, o := range []runtime.Object{receipt, marker, claim, pv} {
					if err := h.kube.Tracker().Add(o); err != nil {
						t.Fatal(err)
					}
				}
				if err := errors.Join(auth.Fence(ctx), auth.Retain(ctx, receiptUID, digest), auth.BeforeHelm(ctx, receiptUID, digest)); err != nil {
					t.Fatal(err)
				}
				if scenario == "other-receipt" {
					return doc, markerUID, nil
				}
				return doc, receiptUID, nil
			}
			if scenario == "check-refused" {
				h.check = func(context.Context, kubernetes.Interface, metadata.Interface, client.Reader, []byte, bootstrap.FreshFleetTarget) error {
					return errors.New("cannot confirm absence of prior fleet object ConfigMap/kernel")
				}
			}
			code, stdout, stderr := h.run(t, "install")
			switch scenario {
			case "ok":
				if code != 0 || installs != 1 || !strings.Contains(stdout, want) || !bytes.Equal(doc, make([]byte, len(doc))) {
					t.Fatalf("install not reported: %d\n%s\n%s", code, stdout, stderr)
				}
			case "refused":
				if code != 1 || !strings.Contains(stderr, "FAIL install: fresh fleet installation unconfirmed") {
					t.Fatalf("refusal not reported: %d\n%s", code, stderr)
				}
			case "unauthorized", "other-receipt":
				if code != 1 || strings.Contains(stdout, "PASS install") || !strings.Contains(stderr, "not the installation this job authorized") {
					t.Fatalf("unauthorized result accepted: %d\n%s\n%s", code, stdout, stderr)
				}
			case "check-refused":
				if code != 1 || installs != 0 || !strings.Contains(stderr, "FAIL check") {
					t.Fatalf("installed without a passing pre-run: %d\n%s", code, stderr)
				}
			}
		})
	}
}

func TestSourceSecretPins(t *testing.T) {
	for _, scenario := range []string{"uid", "resource-version", "content", "mutable", "extra-key", "missing-key", "type", "deleting", "missing", "pipeline"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t)
			s := h.secret
			switch scenario {
			case "uid":
				s.UID = "6e2c8b63-ad54-4d9f-9f1f-4b4f1f7f3c22"
			case "resource-version":
				s.ResourceVersion = "123456790"
			case "content":
				s.Data[bootstrap.UniConfigSecretKey] = append(s.Data[bootstrap.UniConfigSecretKey], '\n')
			case "mutable":
				s.Immutable = nil
			case "extra-key":
				s.Data["other"] = []byte("x")
			case "missing-key":
				s.Data = map[string][]byte{"other": s.Data[bootstrap.UniConfigSecretKey]}
			case "type":
				s.Type = corev1.SecretTypeDockerConfigJson
			case "deleting":
				s.DeletionTimestamp = ptr.To(metav1.Now())
				s.Finalizers = []string{"test.invalid/hold"}
			case "missing":
				s.Name = "other"
			case "pipeline":
				h.pins = strings.Replace(h.pins, `"pipeline_id": "3240000000"`, `"pipeline_id": "3239999999"`, 1)
			}
			if code, _, stderr := h.run(t, "check"); code != 1 || h.checks != 0 || !strings.HasPrefix(stderr, "FAIL ") {
				t.Fatalf("unpinned source accepted: %d %s", code, stderr)
			}
		})
	}
}

func TestDeadlineFromJobStart(t *testing.T) {
	h := newHarness(t)
	h.env = map[string]string{"CI_JOB_STARTED_AT": time.Now().UTC().Add(-26 * time.Minute).Format(time.RFC3339)}
	if code, _, stderr := h.run(t, "check"); code != 1 || !strings.Contains(stderr, "FAIL pins: the job's deadline has already passed") || len(h.kube.Actions()) != 0 {
		t.Fatalf("ran past the job's deadline: %d %s", code, stderr)
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"check"}, {"apply", "pins.json"}, {"install", "pins.json", "extra"}} {
		var stdout, stderr bytes.Buffer
		if run(args, jobEnv(nil), &stdout, &stderr, deps{}) != 2 || stdout.Len() != 0 {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, _, err := connect(t.Context(), ""); err == nil {
		t.Fatal("connected without an explicit kubeconfig")
	}
}

func TestRestoreBindRequiresPreflight(t *testing.T) {
	h := newHarness(t)
	// The harness permits the read-only check but has no pinned namespaces.
	code, stdout, stderr := h.run(t, "restore-bind")
	if code != 1 || h.checks != 1 || !strings.Contains(stderr, "FAIL restore-bind: unexpected installation namespace identity") {
		t.Fatalf("restore binding skipped installer preflight: %d %s %s", code, stdout, stderr)
	}
	h.onlyReads(t)
}

func TestRestorePreparePreflight(t *testing.T) {
	h := newHarness(t)
	code, _, stderr := h.run(t, "restore-prepare", "operator@sha256:"+strings.Repeat("a", 64))
	if code != 1 || h.checks != 1 || !strings.Contains(stderr, "FAIL restore-prepare: unexpected installation namespace identity") {
		t.Fatalf("missing preparation preflight: %d %s", code, stderr)
	}
	h.onlyReads(t)
}

func TestRestorePrepareRefusals(t *testing.T) {
	h := newHarness(t)
	if code, _, stderr := h.run(t, "restore-prepare", "operator:latest"); code != 1 || !strings.Contains(stderr, "expected pinned replacement helper") {
		t.Fatal(stderr)
	}
	h.onlyReads(t)
	p := testPins(t)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := p.retention(h.store).RetainReplacement(ctx, []byte("prior")); err != nil {
		t.Fatal(err)
	}
	h.store.writes = 0
	if code, _, stderr := h.run(t, "restore-prepare", "operator@sha256:"+strings.Repeat("a", 64)); code != 1 || !strings.Contains(stderr, "prior replacement evidence") {
		t.Fatal(stderr)
	}
	h.onlyReads(t)
}

func TestRestorePrepareEvidence(t *testing.T) {
	h := newHarness(t)
	p, err := parsePins([]byte(h.pins), jobEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	k := fake.NewClientset(h.secret)
	r := p.retention(h.store)
	a := newAuthority(p, k, r, io.Discard)
	stage := bootstrap.RestoreStage{ClaimUID: claimUID, VolumeUID: volumeUID, Handle: "disk"}
	image := "operator@sha256:" + strings.Repeat("a", 64)
	if err := a.retainReplacement(ctx, stage, image); err != nil {
		t.Fatal(err)
	}
	o, _ := r.Location()
	o.Name += ".replacement"
	body := h.store.objects[o]
	var got replacementEvidence
	if json.Unmarshal(body, &got) != nil || got != (replacementEvidence{1, p.target(), stage, p.SourceSecret.UID, p.SourceSecret.SHA256, image}) || bytes.Contains(body, []byte(sourceSentinel)) || h.store.writes != 1 {
		t.Fatal("wrong retained replacement evidence")
	}
	h.secret.ResourceVersion = "999"
	a = newAuthority(p, fake.NewClientset(h.secret), r, io.Discard)
	if a.retainReplacement(ctx, stage, image) == nil || h.store.writes != 1 {
		t.Fatal("wrote after source changed")
	}
}

func TestRestoreEstablish(t *testing.T) {
	for _, tc := range []string{"missing-record", "wrong-job", "latest", "measured", "preissued", "unknown", "source", "helper", "aliased", "prior", "invalid-helper", "valid-record"} {
		t.Run(tc, func(t *testing.T) {
			h := newHarness(t)
			h.env = map[string]string{"CI_JOB_ID": "401"}
			p, err := parsePins([]byte(h.pins), jobEnv(nil))
			if err != nil {
				t.Fatal(err)
			}
			stage := bootstrap.RestoreStage{ClaimUID: claimUID, VolumeUID: volumeUID, Handle: "disk"}
			helper := "operator@sha256:" + strings.Repeat("a", 64)
			plan := bootstrap.KernelRestore{Target: p.target(), ClaimUID: claimUID, VolumeUID: volumeUID, Handle: "disk", Manifest: [32]byte{1}, Targets: [32]byte{2}, Secret: "restore-input", Image: approvedImage, MaxBytes: 1234, Stopped: "old", Copy: "backup", Pinned: "latest", Measured: "observed"}
			request := restorePins{ProjectID: p.ProjectID, PipelineID: p.PipelineID, JobID: "401", DeadlineSeconds: p.DeadlineSeconds, ReceiptPrefix: p.ReceiptPrefix, Plan: plan, ConfigSHA256: docSHA, BootstrapSHA256: docSHA, Stages: map[string]bootstrap.RestoreStage{}}
			for _, name := range []string{"old", "backup", "latest", "observed"} {
				request.Stages[name] = bootstrap.RestoreStage{ClaimUID: "c-" + name, VolumeUID: "v-" + name, Handle: "h-" + name}
			}
			dir := t.TempDir()
			write := func(name string, data []byte) string {
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
				return path
			}
			if tc == "wrong-job" {
				request.JobID = "402"
			}
			if tc == "aliased" {
				request.Plan.Targets = request.Plan.Manifest
			}
			if tc == "invalid-helper" {
				helper = "operator:latest"
			}
			if tc == "preissued" {
				request.Plan.MarkerUID = markerUID
			}
			if tc == "latest" {
				plan.Manifest[0]++
			}
			if tc == "measured" {
				plan.Targets[0]++
			}
			if tc == "source" {
				h.secret.ResourceVersion = "222"
			}
			raw, err := jsonv2.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			if tc == "unknown" {
				raw = append([]byte(`{"approved":true,`), raw[1:]...)
			}
			if tc != "missing-record" {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				if tc == "prior" {
					if err := p.retention(h.store).Retain(ctx, receiptUID, docSHA); err != nil {
						t.Fatal(err)
					}
				}
				data, err := json.Marshal(replacementEvidence{1, p.target(), stage, p.SourceSecret.UID, p.SourceSecret.SHA256, helper})
				if err != nil {
					t.Fatal(err)
				}
				if err := p.retention(h.store).RetainReplacement(ctx, data); err != nil {
					t.Fatal(err)
				}
			}
			if tc == "helper" {
				helper = approvedImage
			}
			before := h.store.writes
			latest := write("latest", fmt.Appendf(nil, "%x\n", plan.Manifest))
			measured := write("measured", fmt.Appendf(nil, "%x", plan.Targets))
			if tc == "aliased" {
				measured = latest
			}
			if tc == "valid-record" {
				path := write("plan", raw)
				if code, _, _ := h.run(t, "restore-dispatch", path, helper, latest, measured); code != 2 {
					t.Fatal("unexpected dispatch command")
				}
				code, _, stderr := h.run(t, "restore-check", path, helper, latest, measured)
				if code != 1 || !strings.Contains(stderr, "FAIL restore-check") || len(h.kube.Actions()) != 0 {
					t.Fatalf("incomplete handoff: %d %s", code, stderr)
				}
			}
			code, _, stderr := h.run(t, "restore-establish", write("plan", raw), helper, latest, measured)
			if code != 1 || !strings.Contains(stderr, "FAIL restore-establish") || h.store.writes != before || h.checks != 0 {
				t.Fatalf("code %d %s", code, stderr)
			}
			if (tc == "valid-record") != strings.Contains(stderr, "storage or configuration") {
				t.Fatal(stderr)
			}
			for _, a := range h.kube.Actions() {
				if a.GetVerb() != "get" && a.GetVerb() != "list" {
					t.Fatal("unexpected mutation")
				}
			}
		})
	}
}
