// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tacplus-dev/operator/pkg/bootstrap"
)

// repairPins is the reviewed input of one kernel image repair: the running
// job, the installation as its receipt records it, and the approved change.
// No other field is accepted. Values that name the
// installation are compared with the receipt, its retained record and the
// live volume and marker, so a wrong one is refused there.
type repairPins struct {
	ProjectID         string `json:"project_id"`
	PipelineID        string `json:"pipeline_id"`
	InstallProjectID  string `json:"install_project_id"`
	InstallPipelineID string `json:"install_pipeline_id"`
	KubeSystemUID     string `json:"kube_system_uid"`
	Namespace         string `json:"namespace"`
	NamespaceUID      string `json:"namespace_uid"`
	OwnerNamespace    string `json:"owner_namespace"`
	OwnerNamespaceUID string `json:"owner_namespace_uid"`
	StorageClass      string `json:"storage_class"`
	Driver            string `json:"driver"`
	InstallationID    string `json:"installation_id"`
	ReceiptPrefix     string `json:"receipt_prefix"`
	ReceiptUID        string `json:"receipt_uid"`
	ConfigSHA256      string `json:"config_sha256"`
	HelmRevision      int    `json:"helm_revision"`
	CurrentImage      string `json:"current_image"`
	ApprovedImage     string `json:"approved_image"`
	DeadlineSeconds   int64  `json:"deadline_seconds"`
}

// installation is the pins the installation ran with, as far as its receipt
// records them.
func (p repairPins) installation() pins {
	return pins{ProjectID: p.InstallProjectID, PipelineID: p.InstallPipelineID, KubeSystemUID: p.KubeSystemUID,
		Namespace: p.Namespace, NamespaceUID: p.NamespaceUID, OwnerNamespace: p.OwnerNamespace, OwnerNamespaceUID: p.OwnerNamespaceUID,
		StorageClass: p.StorageClass, Driver: p.Driver, InstallationID: p.InstallationID, ReceiptPrefix: p.ReceiptPrefix}
}

// repair corrects the kernel image of an established installation. Its lines
// name objects, UIDs and digests only.
func repair(raw []byte, getenv func(string) string, stdout, stderr io.Writer, d deps) int {
	fail := func(stage string, err error) int {
		fmt.Fprintf(stderr, "FAIL %s: %v\n", stage, err)
		return 1
	}
	var p repairPins
	if err := json.Unmarshal(raw, &p, json.RejectUnknownMembers(true)); err != nil {
		return fail("pins", fmt.Errorf("invalid pins file: %w", err))
	}
	deadline, err := jobDeadline(getenv, p.ProjectID, p.PipelineID, p.DeadlineSeconds)
	if err != nil {
		return fail("pins", err)
	}
	if !time.Now().Before(deadline) {
		return fail("pins", errors.New("the job's deadline has already passed"))
	}
	if !positive(p.InstallProjectID) {
		return fail("pins", errors.New("install_project_id must be a positive decimal ID"))
	}
	if !uuidPattern.MatchString(p.ReceiptUID) || !sha256hex.MatchString(p.ConfigSHA256) {
		return fail("pins", errors.New("receipt_uid must be a lowercase UUID and config_sha256 a lowercase hex sha256"))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	c, closeClients, err := d.connect(ctx, getenv("KUBECONFIG"))
	if err != nil {
		return fail("connect", err)
	}
	defer closeClients()
	installed := p.installation()
	owner := newAuthority(installed, c.kube, installed.retention(c.store), stdout)
	owner.receiptUID, owner.digest = p.ReceiptUID, p.ConfigSHA256
	if err := d.repair(ctx, c.config, bootstrap.KernelRepair{Namespace: p.Namespace, Revision: p.HelmRevision,
		Current: p.CurrentImage, Approved: p.ApprovedImage}, owner.established); err != nil {
		return fail("repair", err)
	}
	fmt.Fprintf(stdout, "PASS repair receipt_uid=%s from_revision=%d image=%s: check that kernel becomes Ready\n", p.ReceiptUID, p.HelmRevision, p.ApprovedImage)
	return 0
}
