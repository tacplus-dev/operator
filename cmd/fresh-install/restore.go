// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/tacplus-dev/operator/pkg/bootstrap"
)

// The outer IDs select the restore job. Plan.Target belongs to the replacement
// installation's retained receipt. No approval or observation comes from JSON.
type restorePins struct {
	ProjectID       string                            `json:"project_id"`
	PipelineID      string                            `json:"pipeline_id"`
	JobID           string                            `json:"job_id"`
	DeadlineSeconds int64                             `json:"deadline_seconds"`
	ReceiptPrefix   string                            `json:"receipt_prefix"`
	ConfigSHA256    string                            `json:"config_sha256"`
	BootstrapSHA256 string                            `json:"bootstrap_sha256"`
	Stages          map[string]bootstrap.RestoreStage `json:"stages"`
	Plan            bootstrap.KernelRestore           `json:"plan"`
}

func runRestore(args []string, raw []byte, getenv func(string) string, stdout, stderr io.Writer, d deps) int {
	fail := func(reason string) int {
		fmt.Fprintf(stderr, "FAIL %s: %s\n", args[0], reason)
		return 1
	}
	full := len(args) == 6
	establish := args[0] == "restore-establish"
	var installed pins
	if full {
		var err error
		installed, err = reviewedPins(raw)
		if err != nil {
			return fail("invalid preparation pins")
		}
		raw, err = os.ReadFile(args[2])
		if err != nil {
			return fail("missing restore plan")
		}
	}
	var p restorePins
	if json.Unmarshal(raw, &p, json.RejectUnknownMembers(true)) != nil || !positive(p.JobID) || p.JobID != getenv("CI_JOB_ID") ||
		!sha256hex.MatchString(p.ConfigSHA256) || !sha256hex.MatchString(p.BootstrapSHA256) {
		return fail("invalid restore pins or job")
	}
	deadline, err := jobDeadline(getenv, p.ProjectID, p.PipelineID, p.DeadlineSeconds)
	if err != nil || !time.Now().Before(deadline) {
		return fail("job scope or deadline refused")
	}
	plan := p.Plan
	t := plan.Target
	if full {
		empty := plan.ReceiptUID == "" && plan.SecretUID == "" && plan.MarkerUID == "" && plan.MarkerVersion == ""
		complete := uuidPattern.MatchString(plan.ReceiptUID) && plan.SecretUID != "" && plan.MarkerUID != "" && plan.MarkerVersion != ""
		if (establish && !empty) || (!establish && !complete) || !bootstrap.ValidReplacementHelper(args[3]) ||
			plan.Target != installed.target() || p.ReceiptPrefix != installed.ReceiptPrefix ||
			!independentDigests(args[4], args[5], plan) {
			return fail("invalid preparation, publication or mapping pins")
		}
		installed.deadlineAt = deadline
	} else {
		installed = pins{ProjectID: t.ProjectID, PipelineID: t.PipelineID, KubeSystemUID: t.ClusterUID, Namespace: t.Namespace, NamespaceUID: t.NamespaceUID,
			OwnerNamespace: t.OwnerNamespace, OwnerNamespaceUID: t.OwnerNamespaceUID, InstallationID: t.InstallationID, StorageClass: t.StorageClass, Driver: t.Driver, ReceiptPrefix: p.ReceiptPrefix, deadlineAt: deadline}
		if _, err := installed.retention(nil).Location(); err != nil || !uuidPattern.MatchString(plan.ReceiptUID) {
			return fail("invalid replacement receipt pins")
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	c, closeClients, err := d.connect(ctx, getenv("KUBECONFIG"))
	if err != nil {
		return fail("connection unavailable")
	}
	defer closeClients()
	a := newAuthority(installed, c.kube, installed.retention(c.store), stdout)
	scope := ""
	check := func() error { return p.checkOwner(ctx, a) }
	if full {
		stage := bootstrap.RestoreStage{ClaimUID: plan.ClaimUID, VolumeUID: plan.VolumeUID, Handle: plan.Handle}
		evidence, err := installed.replacementRecord(stage, args[3])
		if err != nil || (establish && a.record.CheckAbsent(ctx) != nil) || a.record.VerifyReplacement(ctx, evidence) != nil {
			return fail("replacement or receipt slot unconfirmed")
		}
		source, err := installed.readSource(ctx, c.kube)
		if err != nil {
			return fail("source unconfirmed")
		}
		defer clear(source)
		fence := func(ctx context.Context) error {
			current, err := installed.readSource(ctx, c.kube)
			clear(current)
			if err != nil || a.record.VerifyReplacement(ctx, evidence) != nil || !independentDigests(args[4], args[5], plan) {
				return errRefused
			}
			// Only establishment acquires a receipt via Retain. Both check modes
			// verify the plan receipt and retained record in checkOwner.
			if establish && a.receiptUID != "" && a.record.Verify(ctx, a.receiptUID, p.ConfigSHA256) != nil {
				return errRefused
			}
			return a.Fence(ctx)
		}
		if establish {
			p.Plan, err = bootstrap.EstablishKernelRestore(ctx, c.kube, c.meta, source, plan, p.Stages, p.ConfigSHA256, p.BootstrapSHA256, fence, a.Retain)
			if err != nil || p.checkOwner(ctx, a) != nil || fence(ctx) != nil {
				return fail("storage or configuration unconfirmed, keep isolated and reconcile")
			}
			fmt.Fprintf(stdout, "PASS restore-establish receipt_uid=%s marker_uid=%s marker_version=%q secret_uid=%s no restore authorized\n", printable(p.Plan.ReceiptUID), printable(p.Plan.MarkerUID), p.Plan.MarkerVersion, printable(p.Plan.SecretUID))
			return 0
		}
		if d.checkRestoreSource == nil || d.checkRestoreSource(source, plan, p.ConfigSHA256, p.BootstrapSHA256) != nil {
			return fail("source, image or configuration changed")
		}
		scope = "preparation verified, "
		check = func() error {
			if fence(ctx) != nil {
				return errRefused
			}
			return p.checkOwner(ctx, a)
		}
	}
	if check() != nil {
		return fail("replacement owner evidence unavailable")
	}
	if bootstrap.CheckKernelRestoreStorage(ctx, c.kube, c.meta, plan, p.Stages, p.BootstrapSHA256) != nil {
		return fail("stopped storage, input or writer inventory unconfirmed")
	}
	if check() != nil {
		return fail("replacement owner evidence changed")
	}
	fmt.Fprintf(stdout, "PASS restore-check receipt_uid=%s %ssnapshot only, no restore authorized\n", plan.ReceiptUID, scope)
	return 0
}

// The installation record binds the receipt and configuration only. It
// cannot attest to the current job, publication or contents of the disks.
func (p restorePins) checkOwner(ctx context.Context, a *authority) error {
	plan := p.Plan
	t := plan.Target
	api := a.kube.CoreV1()
	r, err := api.ConfigMaps(t.OwnerNamespace).Get(ctx, bootstrap.FreshReceiptName, meta.GetOptions{})
	if err != nil || !a.pinnedReceipt(r, plan.ReceiptUID, p.ConfigSHA256) || r.Data["claim_uid"] != plan.ClaimUID ||
		r.Data["marker_uid"] != plan.MarkerUID || r.Data["volume_uid"] != plan.VolumeUID || r.Data["handle"] != plan.Handle {
		return errRefused
	}
	claim, err := api.PersistentVolumeClaims(t.Namespace).Get(ctx, "data-kernel-0", meta.GetOptions{})
	if err != nil || string(claim.UID) != plan.ClaimUID || claim.Spec.VolumeName != r.Data["volume_name"] ||
		claim.DeletionTimestamp != nil || claim.Status.Phase != core.ClaimBound || !exclusive(claim.Spec.AccessModes) ||
		claim.Spec.DataSource != nil || claim.Spec.DataSourceRef != nil || ptr.Deref(claim.Spec.StorageClassName, "") != t.StorageClass ||
		ptr.Deref(claim.Spec.VolumeMode, core.PersistentVolumeFilesystem) != core.PersistentVolumeFilesystem {
		return errRefused
	}
	if a.record.Verify(ctx, plan.ReceiptUID, p.ConfigSHA256) != nil {
		return errRefused
	}
	return ctx.Err()
}

// Separate protected publisher and measurement files are digest comparisons
// only. They confer no approval and do not establish prior non-use.
func independentDigests(latest, measured string, plan bootstrap.KernelRestore) bool {
	read := func(path string, want [32]byte) os.FileInfo {
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || want == [32]byte{} {
			return nil
		}
		raw, err := io.ReadAll(io.LimitReader(f, 66))
		value := fmt.Sprintf("%x", want)
		if err != nil || string(raw) != value && string(raw) != value+"\n" {
			return nil
		}
		return info
	}
	published, observed := read(latest, plan.Manifest), read(measured, plan.Targets)
	return published != nil && observed != nil && !os.SameFile(published, observed)
}
