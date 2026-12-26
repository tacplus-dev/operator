// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/tacplus-dev/operator/internal/retention"
	"github.com/tacplus-dev/operator/pkg/bootstrap"
)

// pins is the reviewed input of one protected install job. Every field is
// required, and no other, duplicate or differently cased member is accepted.
type pins struct {
	ProjectID         string `json:"project_id"`
	PipelineID        string `json:"pipeline_id"`
	ClusterID         string `json:"cluster_id"`
	KubeSystemUID     string `json:"kube_system_uid"`
	Namespace         string `json:"namespace"`
	NamespaceUID      string `json:"namespace_uid"`
	OwnerNamespace    string `json:"owner_namespace"`
	OwnerNamespaceUID string `json:"owner_namespace_uid"`
	StorageClass      string `json:"storage_class"`
	StorageClassUID   string `json:"storage_class_uid"`
	Driver            string `json:"driver"`
	DriverUID         string `json:"driver_uid"`
	GatewayEdgeUID    string `json:"gateway_edge_uid"`
	InstallationID    string `json:"installation_id"`
	SourceSecret      struct {
		Name            string `json:"name"`
		UID             string `json:"uid"`
		ResourceVersion string `json:"resource_version"`
		SHA256          string `json:"sha256"`
	} `json:"source_secret"`
	ReceiptPrefix   string `json:"receipt_prefix"`
	DeadlineSeconds int64  `json:"deadline_seconds"`
	// deadlineAt is CI_JOB_STARTED_AT plus DeadlineSeconds.
	deadlineAt time.Time
}

var uuidPattern = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
var sha256hex = regexp.MustCompile("^[0-9a-f]{64}$")

func positive(s string) bool {
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && n > 0 && strconv.FormatUint(n, 10) == s
}

// parsePins decodes the pins file strictly and checks it against the running
// GitLab job (jobDeadline).
func parsePins(raw []byte, getenv func(string) string) (pins, error) {
	p, err := reviewedPins(raw)
	if err != nil {
		return pins{}, err
	}
	if p.deadlineAt, err = jobDeadline(getenv, p.ProjectID, p.PipelineID, p.DeadlineSeconds); err != nil {
		return pins{}, err
	}
	return p, nil
}

// Installation pins can belong to an earlier preparation pipeline. The
// consuming job checks its own scope and deadline separately.
func reviewedPins(raw []byte) (pins, error) {
	var p pins
	if err := json.Unmarshal(raw, &p, json.RejectUnknownMembers(true)); err != nil {
		return pins{}, fmt.Errorf("invalid pins file: %w", err)
	}
	if p.ClusterID == "" {
		return pins{}, errors.New("cluster_id is required")
	}
	seen := map[string]bool{}
	for _, id := range []struct{ name, value string }{{"kube_system_uid", p.KubeSystemUID}, {"namespace_uid", p.NamespaceUID},
		{"owner_namespace_uid", p.OwnerNamespaceUID}, {"storage_class_uid", p.StorageClassUID}, {"driver_uid", p.DriverUID},
		{"gateway_edge_uid", p.GatewayEdgeUID}, {"installation_id", p.InstallationID}, {"source_secret.uid", p.SourceSecret.UID}} {
		if !uuidPattern.MatchString(id.value) || id.value == "00000000-0000-0000-0000-000000000000" || seen[id.value] {
			return pins{}, fmt.Errorf("%s must be a distinct lowercase UUID", id.name)
		}
		seen[id.value] = true
	}
	for _, ns := range []string{p.Namespace, p.OwnerNamespace} {
		if len(validation.IsDNS1123Label(ns)) != 0 || ns == "kube-system" {
			return pins{}, fmt.Errorf("invalid namespace %q", ns)
		}
	}
	if p.Namespace == p.OwnerNamespace {
		return pins{}, errors.New("owner_namespace must differ from namespace")
	}
	for _, name := range []string{p.StorageClass, p.Driver, p.SourceSecret.Name} {
		if len(validation.IsDNS1123Subdomain(name)) != 0 {
			return pins{}, fmt.Errorf("invalid object name %q", name)
		}
	}
	if !positive(p.SourceSecret.ResourceVersion) || !sha256hex.MatchString(p.SourceSecret.SHA256) {
		return pins{}, errors.New("source_secret needs a decimal resource_version and a lowercase hex sha256")
	}
	if _, err := p.retention(nil).Location(); err != nil {
		return pins{}, errors.New("receipt_prefix must be gs://<bucket>/<path>")
	}
	return p, nil
}

// jobDeadline checks reviewed input against the running GitLab job: a
// protected ref, the same project and pipeline, and a deadline that, counted
// like CI_JOB_TIMEOUT from the job's start, ends before GitLab would stop it.
func jobDeadline(getenv func(string) string, project, pipeline string, seconds int64) (time.Time, error) {
	// A guard against running from the wrong ref, not a boundary: project
	// variables can override predefined ones. The protected credentials are.
	if getenv("CI_COMMIT_REF_PROTECTED") != "true" {
		return time.Time{}, errors.New("the job must run on a protected ref")
	}
	if !positive(project) || !positive(pipeline) {
		return time.Time{}, errors.New("project_id and pipeline_id must be positive decimal IDs")
	}
	if project != getenv("CI_PROJECT_ID") || pipeline != getenv("CI_PIPELINE_ID") {
		return time.Time{}, errors.New("pins belong to another project or pipeline")
	}
	timeout, err := strconv.ParseInt(getenv("CI_JOB_TIMEOUT"), 10, 64)
	if err != nil || seconds <= 0 || seconds >= timeout {
		return time.Time{}, errors.New("deadline_seconds must be positive and shorter than CI_JOB_TIMEOUT")
	}
	started, err := time.Parse(time.RFC3339, getenv("CI_JOB_STARTED_AT"))
	if err != nil {
		return time.Time{}, errors.New("CI_JOB_STARTED_AT must be an RFC 3339 time")
	}
	// A start time ahead of this clock never extends the deadline past now + deadline_seconds.
	if now := time.Now(); started.After(now) {
		started = now
	}
	return started.Add(time.Duration(seconds) * time.Second), nil
}

func (p pins) target() bootstrap.FreshFleetTarget {
	return bootstrap.FreshFleetTarget{
		ProjectID: p.ProjectID, PipelineID: p.PipelineID, ClusterID: p.ClusterID, ClusterUID: p.KubeSystemUID, InstallationID: p.InstallationID,
		Namespace: p.Namespace, NamespaceUID: p.NamespaceUID, OwnerNamespace: p.OwnerNamespace, OwnerNamespaceUID: p.OwnerNamespaceUID,
		StorageClass: p.StorageClass, StorageClassUID: p.StorageClassUID, Driver: p.Driver, DriverUID: p.DriverUID,
		PreservedEdgeUID: types.UID(p.GatewayEdgeUID),
	}
}

// retention names the record by kube-system UID, namespace UID and installation.
func (p pins) retention(s retention.Store) retention.Target {
	return retention.Target{Store: s, Prefix: p.ReceiptPrefix, ProjectID: p.ProjectID, PipelineID: p.PipelineID,
		ClusterUID: p.KubeSystemUID, FleetUID: p.NamespaceUID, InstallationID: p.InstallationID}
}
