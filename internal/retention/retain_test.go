// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package retention

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

type stored struct {
	generation int64
	data       []byte
}

// fakeStore keeps objects in memory with GCS's create-only and generation semantics.
type fakeStore struct {
	objects                     map[Object]stored
	creates                     int
	corrupt, bump, closed, lost bool
}

func (s *fakeStore) Create(_ context.Context, o Object, data []byte) error {
	s.creates++
	if _, ok := s.objects[o]; ok {
		return errors.New("precondition failed")
	}
	if s.lost {
		// The write commits but its response is lost.
		defer func() { s.lost = false }()
		s.objects = map[Object]stored{o: {generation: 1700000000000001, data: bytes.Clone(data)}}
		return errors.New("connection reset")
	}
	if s.objects == nil {
		s.objects = map[Object]stored{}
	}
	if s.corrupt {
		data = append(bytes.Clone(data), ' ')
	}
	s.objects[o] = stored{generation: 1700000000000001, data: bytes.Clone(data)}
	return nil
}

func (s *fakeStore) Generation(_ context.Context, o Object) (int64, error) {
	got, ok := s.objects[o]
	if !ok {
		return 0, ErrNotExist
	}
	if s.bump {
		got.generation++
		s.objects[o] = got
	}
	return got.generation, nil
}

func (s *fakeStore) Read(_ context.Context, o Object, generation int64) ([]byte, error) {
	got, ok := s.objects[o]
	if !ok || got.generation != generation {
		return nil, ErrNotExist
	}
	return bytes.Clone(got.data), nil
}

func (s *fakeStore) Writable(context.Context, string) error {
	if s.closed {
		return errors.New("permission denied")
	}
	return nil
}

const (
	receipt = "5d1b7a52-9c43-4c8e-8f0e-3a3f0f6f2b11"
	digest  = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	prefix  = "gs://example-install-records/install-receipts/v1/tac-seatrials"
)

func target(s Store) Target {
	return Target{Store: s, Prefix: prefix, ProjectID: "10000001", PipelineID: "3240000000",
		ClusterUID: "a1c559ba-1111-4663-a29d-ea88b680fa01", FleetUID: "b256ea1e-2222-4913-98cb-3c5c8de68b02",
		InstallationID: "0abca429-c61d-4139-9351-ea885cca634f"}
}

var wantObject = Object{Bucket: "example-install-records",
	Name: "install-receipts/v1/tac-seatrials/a1c559ba-1111-4663-a29d-ea88b680fa01/b256ea1e-2222-4913-98cb-3c5c8de68b02/0abca429-c61d-4139-9351-ea885cca634f.json"}

const wantRecord = `{"config_sha256":"` + digest + `","pipeline_id":"3240000000","project_id":"10000001","receipt_uid":"` + receipt + `"}` + "\n"

func TestRetain(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	s := &fakeStore{}
	tg := target(s)
	if err := tg.CheckAbsent(ctx); err != nil {
		t.Fatalf("absent record refused: %v", err)
	}
	if err := tg.Retain(ctx, receipt, digest); err != nil {
		t.Fatalf("retain: %v", err)
	}
	if got := s.objects[wantObject]; string(got.data) != wantRecord {
		t.Fatalf("unexpected record %s %q", wantObject.Name, got.data)
	}
	if err := tg.Verify(ctx, receipt, digest); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if tg.CheckAbsent(ctx) == nil {
		t.Fatal("existing record reported absent")
	}
	// The name is stable: a repeat only re-reads the same record, never overwrites it.
	if tg.Retain(ctx, receipt, digest) != nil || string(s.objects[wantObject].data) != wantRecord || s.creates != 2 {
		t.Fatal("repeat did not confirm the same record")
	}
	other := "6e2c8b63-ad54-4d9f-9f1f-4b4f1f7f3c22"
	if tg.Retain(ctx, other, digest) == nil || tg.Verify(ctx, other, digest) == nil || tg.Verify(ctx, receipt, digest[:63]+"0") == nil {
		t.Fatal("accepted a different receipt or digest")
	}
}

func TestRetainRefuses(t *testing.T) {
	for _, scenario := range []string{"existing", "corrupt", "generation-changed", "no-deadline", "cancelled", "receipt", "zero-receipt", "digest", "upper-digest",
		"project", "pipeline", "pipeline-zero", "cluster", "fleet", "installation", "scheme", "trailing-slash", "dot-dot", "no-path", "bucket", "empty-segment", "no-store"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			s := &fakeStore{}
			tg := target(s)
			uid, sum := receipt, digest
			switch scenario {
			case "existing":
				s.objects = map[Object]stored{wantObject: {generation: 1, data: []byte("{}\n")}}
			case "corrupt":
				s.corrupt = true
			case "generation-changed":
				s.bump = true
			case "no-deadline":
				ctx = context.Background()
			case "cancelled":
				cancel()
			case "receipt":
				uid = "receipt-1"
			case "zero-receipt":
				uid = "00000000-0000-0000-0000-000000000000"
			case "digest":
				sum = digest[:63]
			case "upper-digest":
				sum = "9F" + digest[2:]
			case "project":
				tg.ProjectID = "0010000001"
			case "pipeline":
				tg.PipelineID = "pipeline"
			case "pipeline-zero":
				tg.PipelineID = "0"
			case "cluster":
				tg.ClusterUID = "kube-system"
			case "fleet":
				tg.FleetUID = ""
			case "installation":
				tg.InstallationID = "0ABCA429-C61D-4139-9351-EA885CCA634F"
			case "scheme":
				tg.Prefix = "https://storage.googleapis.com/example-install-records/install-receipts"
			case "trailing-slash":
				tg.Prefix = prefix + "/"
			case "dot-dot":
				tg.Prefix = "gs://example-install-records/install-receipts/../other"
			case "no-path":
				tg.Prefix = "gs://example-install-records"
			case "bucket":
				tg.Prefix = "gs://Tacplus/install-receipts"
			case "empty-segment":
				tg.Prefix = "gs://example-install-records/install-receipts//v1"
			case "no-store":
				tg.Store = nil
			}
			if err := tg.Retain(ctx, uid, sum); err == nil {
				t.Fatal("unconfirmed retention accepted")
			}
			if scenario == "existing" && string(s.objects[wantObject].data) != "{}\n" {
				t.Fatal("existing record changed")
			}
			if scenario != "existing" && scenario != "corrupt" && scenario != "generation-changed" && s.creates != 0 {
				t.Fatal("wrote before validating input")
			}
		})
	}
}

func TestRetainLostResponse(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	s := &fakeStore{lost: true}
	if err := target(s).Retain(ctx, receipt, digest); err != nil || string(s.objects[wantObject].data) != wantRecord {
		t.Fatalf("own committed record not confirmed: %v", err)
	}
}

func TestCheckAbsentRefusesUnwritable(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	s := &fakeStore{closed: true}
	if target(s).CheckAbsent(ctx) == nil || s.creates != 0 {
		t.Fatal("unwritable prefix accepted")
	}
}

func TestReplacementRecord(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for _, s := range []*fakeStore{{}, {bump: true}, {corrupt: true}, {lost: true}} {
		r := target(s)
		body := []byte("replacement")
		if err := r.CheckReplacementAbsent(ctx); err != nil {
			t.Fatal(err)
		}
		wantErr := s.bump || s.corrupt || s.lost
		err := r.RetainReplacement(ctx, body)
		if (err != nil) != wantErr {
			t.Fatalf("unexpected retention result %v", err)
		}
		if r.CheckReplacementAbsent(ctx) == nil || r.CheckAbsent(ctx) != nil {
			t.Fatal("replacement must occupy its own slot")
		}
		if r.RetainReplacement(ctx, body) == nil {
			t.Fatal("adopted existing evidence")
		}
	}
}

func TestVerifyReplacement(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	s := &fakeStore{}
	r := target(s)
	data := []byte("prepared")
	if r.VerifyReplacement(ctx, data) == nil || r.RetainReplacement(ctx, data) != nil || r.VerifyReplacement(ctx, data) != nil || r.VerifyReplacement(ctx, []byte("other")) == nil {
		t.Fatal("expected exact retained evidence")
	}
	s.bump = true
	if r.VerifyReplacement(ctx, data) == nil || s.creates != 1 {
		t.Fatal("unstable generation or unexpected write")
	}
}
