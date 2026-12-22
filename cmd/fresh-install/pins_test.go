// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
	"time"
)

const validPins = `{
  "project_id": "10000001",
  "pipeline_id": "3240000000",
  "cluster_id": "seatrials",
  "kube_system_uid": "a1c559ba-1111-4663-a29d-ea88b680fa01",
  "namespace": "tac-seatrials",
  "namespace_uid": "b256ea1e-2222-4913-98cb-3c5c8de68b02",
  "owner_namespace": "fleet-installations",
  "owner_namespace_uid": "1b6f0c55-3d0e-4a39-9a51-0f3e1c7b9d21",
  "storage_class": "hyperdisk-balanced-ext4",
  "storage_class_uid": "2c7e1d66-4e1f-4b4a-8b62-1a4f2d8c0e32",
  "driver": "pd.csi.storage.gke.io",
  "driver_uid": "c37e30fa-3333-4334-9a2c-fc661dbe6d03",
  "gateway_edge_uid": "d4701004-4444-4c3b-9d4e-6a7b8c9d0e11",
  "installation_id": "0abca429-c61d-4139-9351-ea885cca634f",
  "source_secret": {
    "name": "uni-config",
    "uid": "3d8f2e77-5f20-4c5b-9c73-2b5f3e9d1f43",
    "resource_version": "123456789",
    "sha256": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
  },
  "receipt_prefix": "gs://example-install-records/install-receipts/v1/tac-seatrials",
  "deadline_seconds": 1500
}`

func jobEnv(overrides map[string]string) func(string) string {
	env := map[string]string{"CI_PROJECT_ID": "10000001", "CI_PIPELINE_ID": "3240000000", "CI_JOB_TIMEOUT": "1800",
		"CI_JOB_STARTED_AT": time.Now().UTC().Add(-time.Minute).Format(time.RFC3339), "CI_COMMIT_REF_PROTECTED": "true"}
	for k, v := range overrides {
		env[k] = v
	}
	return func(k string) string { return env[k] }
}

func TestParsePins(t *testing.T) {
	p, err := parsePins([]byte(validPins), jobEnv(nil))
	if err != nil {
		t.Fatalf("valid pins refused: %v", err)
	}
	target := p.target()
	if target.Namespace != "tac-seatrials" || target.ClusterUID != "a1c559ba-1111-4663-a29d-ea88b680fa01" || string(target.PreservedEdgeUID) != "d4701004-4444-4c3b-9d4e-6a7b8c9d0e11" ||
		target.OwnerNamespace != "fleet-installations" || target.DriverUID != "c37e30fa-3333-4334-9a2c-fc661dbe6d03" || target.PipelineID != "3240000000" || time.Until(p.deadlineAt) > 1440*time.Second || time.Until(p.deadlineAt) < 1430*time.Second {
		t.Fatalf("unexpected target %+v", target)
	}
	future, err := parsePins([]byte(validPins), jobEnv(map[string]string{"CI_JOB_STARTED_AT": time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}))
	if err != nil || time.Until(future.deadlineAt) > 1500*time.Second {
		t.Fatalf("a future start extended the deadline: %v", err)
	}
	replace := func(old, new string) string {
		if !strings.Contains(validPins, old) {
			t.Fatalf("fixture lacks %q", old)
		}
		return strings.Replace(validPins, old, new, 1)
	}
	for name, tc := range map[string]struct {
		pins string
		env  map[string]string
	}{
		"unknown-field":       {pins: replace(`"deadline_seconds": 1500`, `"deadline_seconds": 1500, "extra": true`)},
		"unknown-nested":      {pins: replace(`"name": "uni-config",`, `"name": "uni-config", "namespace": "other",`)},
		"trailing-value":      {pins: validPins + `{}`},
		"not-object":          {pins: `[]`},
		"empty":               {pins: ``},
		"string-deadline":     {pins: replace(`"deadline_seconds": 1500`, `"deadline_seconds": "1500"`)},
		"numeric-project":     {pins: replace(`"project_id": "10000001"`, `"project_id": 10000001`)},
		"missing-project":     {pins: replace(`"project_id": "10000001",`, ``)},
		"leading-zero":        {pins: replace(`"project_id": "10000001"`, `"project_id": "010000001"`)},
		"project-mismatch":    {env: map[string]string{"CI_PROJECT_ID": "1"}},
		"pipeline-mismatch":   {env: map[string]string{"CI_PIPELINE_ID": "3240000001"}},
		"no-pipeline-env":     {env: map[string]string{"CI_PIPELINE_ID": ""}},
		"no-timeout":          {env: map[string]string{"CI_JOB_TIMEOUT": ""}},
		"no-start":            {env: map[string]string{"CI_JOB_STARTED_AT": ""}},
		"bad-start":           {env: map[string]string{"CI_JOB_STARTED_AT": "1766426400"}},
		"unprotected":         {env: map[string]string{"CI_COMMIT_REF_PROTECTED": "false"}},
		"duplicate-member":    {pins: replace(`"namespace": "tac-seatrials",`, `"namespace": "tac-seatrials", "namespace": "tac-other",`)},
		"cased-member":        {pins: replace(`"namespace": "tac-seatrials",`, `"namespace": "tac-seatrials", "NAMESPACE": "tac-seatrials",`)},
		"deadline-equal":      {env: map[string]string{"CI_JOB_TIMEOUT": "1500"}},
		"deadline-zero":       {pins: replace(`"deadline_seconds": 1500`, `"deadline_seconds": 0`)},
		"deadline-negative":   {pins: replace(`"deadline_seconds": 1500`, `"deadline_seconds": -1`)},
		"no-cluster-id":       {pins: replace(`"cluster_id": "seatrials"`, `"cluster_id": ""`)},
		"uppercase-uid":       {pins: replace(`"a1c559ba-1111-4663-a29d-ea88b680fa01"`, `"A1C559BA-1111-4663-A29D-EA88B680FA01"`)},
		"zero-uid":            {pins: replace(`"installation_id": "0abca429-c61d-4139-9351-ea885cca634f"`, `"installation_id": "00000000-0000-0000-0000-000000000000"`)},
		"short-uid":           {pins: replace(`"driver_uid": "c37e30fa-3333-4334-9a2c-fc661dbe6d03"`, `"driver_uid": "c37e30fa"`)},
		"no-edge":             {pins: replace(`"gateway_edge_uid": "d4701004-4444-4c3b-9d4e-6a7b8c9d0e11"`, `"gateway_edge_uid": ""`)},
		"duplicate-uid":       {pins: replace(`"owner_namespace_uid": "1b6f0c55-3d0e-4a39-9a51-0f3e1c7b9d21"`, `"owner_namespace_uid": "b256ea1e-2222-4913-98cb-3c5c8de68b02"`)},
		"bad-namespace":       {pins: replace(`"namespace": "tac-seatrials"`, `"namespace": "Tac_Seatrials"`)},
		"kube-system":         {pins: replace(`"namespace": "tac-seatrials"`, `"namespace": "kube-system"`)},
		"same-owner":          {pins: replace(`"owner_namespace": "fleet-installations"`, `"owner_namespace": "tac-seatrials"`)},
		"bad-class":           {pins: replace(`"storage_class": "hyperdisk-balanced-ext4"`, `"storage_class": "Hyperdisk/ext4"`)},
		"bad-driver":          {pins: replace(`"driver": "pd.csi.storage.gke.io"`, `"driver": ""`)},
		"bad-secret-name":     {pins: replace(`"name": "uni-config"`, `"name": "uni config"`)},
		"bad-resourceversion": {pins: replace(`"resource_version": "123456789"`, `"resource_version": ""`)},
		"bad-sha":             {pins: replace(`"sha256": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"`, `"sha256": "9F86"`)},
		"bad-prefix":          {pins: replace(`"receipt_prefix": "gs://example-install-records/install-receipts/v1/tac-seatrials"`, `"receipt_prefix": "gs://example-install-records/"`)},
	} {
		t.Run(name, func(t *testing.T) {
			in := tc.pins
			if in == "" && name != "empty" {
				in = validPins
			}
			if _, err := parsePins([]byte(in), jobEnv(tc.env)); err == nil {
				t.Fatal("accepted invalid pins")
			}
		})
	}
}
