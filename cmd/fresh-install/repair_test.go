// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	"github.com/tacplus-dev/operator/pkg/bootstrap"
)

const (
	brokenImage   = "ghcr.io/tacplus-dev/kernel@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	approvedImage = "ghcr.io/tacplus-dev/kernel@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

const validRepair = `{
  "project_id": "20000002",
  "pipeline_id": "3250000000",
  "install_project_id": "10000001",
  "install_pipeline_id": "3240000000",
  "kube_system_uid": "a1c559ba-1111-4663-a29d-ea88b680fa01",
  "namespace": "tac-seatrials",
  "namespace_uid": "b256ea1e-2222-4913-98cb-3c5c8de68b02",
  "owner_namespace": "fleet-installations",
  "owner_namespace_uid": "1b6f0c55-3d0e-4a39-9a51-0f3e1c7b9d21",
  "storage_class": "hyperdisk-balanced-ext4",
  "driver": "pd.csi.storage.gke.io",
  "installation_id": "0abca429-c61d-4139-9351-ea885cca634f",
  "receipt_prefix": "gs://example-install-records/install-receipts/v1/tac-seatrials",
  "receipt_uid": "` + receiptUID + `",
  "config_sha256": "` + docSHA + `",
  "helm_revision": 2,
  "current_image": "` + brokenImage + `",
  "approved_image": "` + approvedImage + `",
  "deadline_seconds": 1500
}`

// The repair job runs in another project and a later pipeline than the
// installation's. It changes nothing until the receipt, its retained record,
// the volume and the marker are the pinned installation's.
func TestRepair(t *testing.T) {
	other := "11111111-2222-4333-8444-555555555555"
	for name, tc := range map[string]struct {
		from, to string
		stage    string // the refusing stage, empty for a repair
		denied   bool   // the owner refuses the installation
	}{
		"ok":                {},
		"other-receipt":     {from: receiptUID, to: other, stage: "repair", denied: true},
		"other-document":    {from: docSHA, to: strings.Repeat("0", 64), stage: "repair", denied: true},
		"other-install":     {from: "0abca429-c61d-4139-9351-ea885cca634f", to: other, stage: "repair", denied: true},
		"other-pipeline":    {from: "3240000000", to: "3230000000", stage: "repair", denied: true},
		"other-namespace":   {from: "b256ea1e-2222-4913-98cb-3c5c8de68b02", to: other, stage: "repair", denied: true},
		"other-records":     {from: "example-install-records", to: "other-install-records", stage: "repair", denied: true},
		"other-project":     {from: `"install_project_id": "10000001"`, to: `"install_project_id": "20000002"`, stage: "repair", denied: true},
		"not-this-project":  {from: `"project_id": "20000002"`, to: `"project_id": "10000001"`, stage: "pins"},
		"no-project":        {from: "  \"install_project_id\": \"10000001\",\n", to: "", stage: "pins"},
		"not-this-pipeline": {from: "3250000000", to: "3240000000", stage: "pins"},
		"unknown-member":    {from: `"helm_revision"`, to: `"revision"`, stage: "pins"},
		"no-receipt":        {from: receiptUID, to: "", stage: "pins"},
		"no-digest":         {from: docSHA, to: "", stage: "pins"},
		"no-deadline":       {from: "1500", to: "0", stage: "pins"},
	} {
		t.Run(name, func(t *testing.T) {
			p := testPins(t)
			receipt, marker, claim, pv := established(p)
			kube, store := fake.NewClientset(receipt, marker, claim, pv), &memStore{}
			bounded, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if err := p.retention(store).Retain(bounded, receiptUID, docSHA); err != nil {
				t.Fatal(err)
			}
			writes, repairs, denied := store.writes, 0, false
			d := deps{
				connect: func(context.Context, string) (*clients, func(), error) {
					return &clients{config: &rest.Config{}, kube: kube, store: store}, func() {}, nil
				},
				repair: func(ctx context.Context, cfg *rest.Config, r bootstrap.KernelRepair, verify func(context.Context) error) error {
					if _, ok := ctx.Deadline(); !ok || cfg == nil || r != (bootstrap.KernelRepair{Namespace: "tac-seatrials", Revision: 2, Current: brokenImage, Approved: approvedImage}) {
						t.Fatalf("repair called with %+v", r)
					}
					if err := verify(ctx); err != nil {
						denied = true
						return errors.New("refused")
					}
					repairs++
					return nil
				},
			}
			path := filepath.Join(t.TempDir(), "pins.json")
			if err := os.WriteFile(path, []byte(strings.Replace(validRepair, tc.from, tc.to, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := run([]string{"repair", path}, jobEnv(map[string]string{"CI_PROJECT_ID": "20000002", "CI_PIPELINE_ID": "3250000000"}), &stdout, &stderr, d)
			if tc.stage == "" {
				if code != 0 || repairs != 1 || !strings.Contains(stdout.String(), "PASS repair receipt_uid="+receiptUID+" from_revision=2 image="+approvedImage) || stderr.Len() != 0 {
					t.Fatalf("repair failed: %d\n%s\n%s", code, &stdout, &stderr)
				}
			} else if code != 1 || repairs != 0 || denied != tc.denied || !strings.HasPrefix(stderr.String(), "FAIL "+tc.stage+": ") {
				t.Fatalf("repaired: %d\n%s\n%s", code, &stdout, &stderr)
			}
			for _, ac := range kube.Actions() {
				if ac.GetVerb() != "get" {
					t.Fatalf("the owner sent %s", ac.GetVerb())
				}
			}
			if store.writes != writes {
				t.Fatal("the repair wrote an installation record")
			}
		})
	}
}
