// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

// Command fresh-install runs a fresh fleet installation from a protected
// GitLab pipeline job. The job is the supervisor: its reviewed pins file
// names every identity, its deadline bounds the run, and it holds the
// installation's authority (bootstrap.FreshFleetAuthority).
//
//	fresh-install check   <pins.json>   read-only pre-run; never writes
//	fresh-install install <pins.json>   the same pre-run, then bootstrap.InstallFreshFleet
//	fresh-install repair  <pins.json>   correct the kernel image of that installation later (repairPins)
//	fresh-install restore-bind <pins.json>   bind a disposable replacement without initialization
//	fresh-install restore-prepare <pins.json> <operator-image@sha256:...>   fresh bind, prepare and retain evidence
//	fresh-install restore-establish <fresh.json> <plan.json> <helper@sha256:...> <latest.sha256> <measured-targets.sha256>
//	fresh-install restore-check <fresh.json> <plan.json> <helper@sha256:...> <latest.sha256> <measured-targets.sha256>
//	fresh-install restore-check <pins.json>   read-only planned restore evidence (restorePins)
//
// The job runs on a protected ref and supplies KUBECONFIG, an explicit file
// (never an in-cluster config or a default kubeconfig location; its exec
// plugin may use the job's application default credentials), and application
// default credentials for the receipt bucket. deadline_seconds counts from
// CI_JOB_STARTED_AT, like CI_JOB_TIMEOUT. Output is pass/fail lines with object
// names, UIDs and digests only. The source Secret and the bound document never reach
// stdout or stderr.
//
// Reproducible build: `just fresh-install`, from a clean checkout of the
// merged commit in the build image tacplus.lock pins (its Go is the toolchain
// go.mod names). It prints the binary's sha256 with that of the generated
// registry it embeds: `tacplus build --tag latest` resolves dependencies at
// build time, so two builds agree only when their registries do.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cloud.google.com/go/storage"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tacplus-dev/operator/internal/retention"
	"github.com/tacplus-dev/operator/pkg/bootstrap"
)

type clients struct {
	config *rest.Config
	kube   kubernetes.Interface
	meta   metadata.Interface
	reader client.Reader
	store  retention.Store
}

type deps struct {
	checkRestoreSource func([]byte, bootstrap.KernelRestore, string, string) error
	connect            func(context.Context, string) (*clients, func(), error)
	check              func(context.Context, kubernetes.Interface, metadata.Interface, client.Reader, []byte, bootstrap.FreshFleetTarget) error
	install            func(context.Context, *rest.Config, []byte, bootstrap.FreshFleetTarget, bootstrap.FreshFleetAuthority) ([]byte, string, error)
	repair             func(context.Context, *rest.Config, bootstrap.KernelRepair, func(context.Context) error) error
}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr,
		deps{connect: connect, check: bootstrap.CheckFreshFleet, install: bootstrap.InstallFreshFleet, repair: bootstrap.RepairFreshKernel,
			checkRestoreSource: bootstrap.CheckKernelRestoreSource}))
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer, d deps) int {
	prepare := len(args) == 3 && args[0] == "restore-prepare"
	fullRestore := len(args) == 6 && (args[0] == "restore-establish" || args[0] == "restore-check")
	if !fullRestore && !prepare && (len(args) != 2 || args[0] != "check" && args[0] != "install" && args[0] != "repair" && args[0] != "restore-bind" && args[0] != "restore-check") {
		fmt.Fprintln(stderr, "usage: fresh-install check|install|repair|restore-bind|restore-check <pins.json> or fresh-install restore-prepare <pins.json> <operator-image@sha256:...> or fresh-install restore-establish|restore-check <fresh.json> <plan.json> <helper@sha256:...> <latest.sha256> <measured-targets.sha256>")
		return 2
	}
	fail := func(stage string, err error) int {
		fmt.Fprintf(stderr, "FAIL %s: %v\n", stage, err)
		return 1
	}
	raw, err := os.ReadFile(args[1])
	if err != nil {
		return fail("pins", errors.New("cannot read pins file"))
	}
	if fullRestore || args[0] == "restore-check" {
		return runRestore(args, raw, getenv, stdout, stderr, d)
	}
	if args[0] == "repair" {
		return repair(raw, getenv, stdout, stderr, d)
	}
	p, err := parsePins(raw, getenv)
	if err != nil {
		return fail("pins", err)
	}
	if !time.Now().Before(p.deadlineAt) {
		return fail("pins", errors.New("the job's deadline has already passed"))
	}
	fmt.Fprintf(stdout, "PASS pins project=%s pipeline=%s namespace=%s namespace_uid=%s installation=%s deadline=%s\n",
		p.ProjectID, p.PipelineID, p.Namespace, p.NamespaceUID, p.InstallationID, p.deadlineAt.UTC().Format(time.RFC3339))
	// Where the runner forwards SIGTERM for a cancelled job, end the run through its context.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	ctx, cancel := context.WithDeadline(ctx, p.deadlineAt)
	defer cancel()
	c, closeClients, err := d.connect(ctx, getenv("KUBECONFIG"))
	if err != nil {
		return fail("connect", err)
	}
	defer closeClients()
	source, err := p.readSource(ctx, c.kube)
	if err != nil {
		return fail("source", err)
	}
	defer clear(source)
	fmt.Fprintf(stdout, "PASS source secret uid=%s resourceVersion=%s sha256=%s\n", p.SourceSecret.UID, p.SourceSecret.ResourceVersion, p.SourceSecret.SHA256)
	record := p.retention(c.store)
	if err := errors.Join(d.check(ctx, c.kube, c.meta, c.reader, source, p.target()), record.CheckAbsent(ctx)); err != nil {
		return fail("check", err)
	}
	fmt.Fprintln(stdout, "PASS check: identities pinned, namespace empty, render collision-free, no prior receipt, marker, release or record")
	if args[0] == "check" {
		return 0
	}
	authority := newAuthority(p, c.kube, record, stdout)
	if prepare {
		if err := record.CheckReplacementAbsent(ctx); err != nil {
			return fail("restore-prepare", err)
		}
		var bound bootstrap.RestoreStage
		retain := func(stage bootstrap.RestoreStage) error {
			bound = stage
			return authority.retainReplacement(ctx, stage, args[2])
		}
		if err := bootstrap.PrepareRestoreReplacement(ctx, c.kube, c.meta, source, p.target(), args[2], authority.Fence, retain); err != nil {
			return fail("restore-prepare", err)
		}
		fmt.Fprintf(stdout, "PASS restore-prepare claim_uid=%s volume_uid=%s replacement evidence retained, no restore authorized\n", bound.ClaimUID, bound.VolumeUID)
		return 0
	}
	if args[0] == "restore-bind" {
		bound, err := bootstrap.BindRestoreReplacement(ctx, c.kube, c.meta, source, p.target(), authority.Fence)
		if err != nil {
			return fail("restore-bind", err)
		}
		fmt.Fprintf(stdout, "PASS restore-bind claim_uid=%s volume_uid=%s handle=%q\n", bound.ClaimUID, bound.VolumeUID, bound.Handle)
		return 0
	}
	doc, receipt, err := d.install(ctx, c.config, source, p.target(), authority.fleet())
	if err != nil {
		return fail("install", err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(doc))
	clear(doc)
	if !authority.confirms(receipt, digest) {
		return fail("install", errors.New("the result is not the installation this job authorized"))
	}
	fmt.Fprintf(stdout, "PASS install receipt_uid=%s config_sha256=%s\n", receipt, digest)
	return 0
}

// This record describes a prepared disk. It contains neither the source
// document nor any approval, restoring marker or installation receipt.
type replacementEvidence struct {
	Version      int                        `json:"version"`
	Target       bootstrap.FreshFleetTarget `json:"target"`
	Replacement  bootstrap.RestoreStage     `json:"replacement"`
	SourceUID    string                     `json:"source_uid"`
	SourceSHA256 string                     `json:"source_sha256"`
	Helper       string                     `json:"helper"`
}

func (p pins) replacementRecord(stage bootstrap.RestoreStage, image string) ([]byte, error) {
	return json.Marshal(replacementEvidence{1, p.target(), stage, p.SourceSecret.UID, p.SourceSecret.SHA256, image})
}

func (a *authority) retainReplacement(ctx context.Context, stage bootstrap.RestoreStage, image string) error {
	p := a.p
	source, err := p.readSource(ctx, a.kube)
	if err != nil {
		return err
	}
	clear(source)
	data, err := p.replacementRecord(stage, image)
	if err != nil {
		return err
	}
	if err := a.Fence(ctx); err != nil {
		return err
	}
	return a.record.RetainReplacement(ctx, data)
}

// readSource returns the uni-config document only from the pinned immutable
// Secret: same UID, resourceVersion and content digest.
func (p pins) readSource(ctx context.Context, kube kubernetes.Interface) ([]byte, error) {
	s, err := kube.CoreV1().Secrets(p.Namespace).Get(ctx, p.SourceSecret.Name, meta.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("cannot read Secret %s/%s: %s", p.Namespace, p.SourceSecret.Name, apierrors.ReasonForError(err))
	}
	data := s.Data[bootstrap.UniConfigSecretKey]
	if string(s.UID) != p.SourceSecret.UID || s.ResourceVersion != p.SourceSecret.ResourceVersion || s.DeletionTimestamp != nil ||
		!ptr.Deref(s.Immutable, false) || s.Type != core.SecretTypeOpaque || len(s.Data) != 1 || len(data) == 0 ||
		fmt.Sprintf("%x", sha256.Sum256(data)) != p.SourceSecret.SHA256 {
		return nil, fmt.Errorf("Secret %s/%s does not match its pins", p.Namespace, p.SourceSecret.Name)
	}
	return data, nil
}

func connect(ctx context.Context, kubeconfig string) (*clients, func(), error) {
	if kubeconfig == "" {
		return nil, nil, errors.New("explicit KUBECONFIG required")
	}
	raw, err := clientcmd.LoadFromFile(kubeconfig)
	if err != nil || raw.CurrentContext == "" {
		return nil, nil, errors.New("invalid protected kubeconfig")
	}
	cfg, err := clientcmd.NewNonInteractiveClientConfig(*raw, raw.CurrentContext, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, nil, errors.New("invalid protected kubeconfig context")
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, errors.New("cannot initialize Kubernetes client")
	}
	md, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, nil, errors.New("cannot initialize metadata client")
	}
	reader, err := client.New(cfg, client.Options{})
	if err != nil {
		return nil, nil, errors.New("cannot initialize object reader")
	}
	gcs, err := storage.NewClient(ctx)
	if err != nil {
		return nil, nil, errors.New("cannot initialize receipt storage client")
	}
	return &clients{config: cfg, kube: kube, meta: md, reader: reader, store: retention.GCS{Client: gcs}}, func() { _ = gcs.Close() }, nil
}
