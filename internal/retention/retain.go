// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

// Package retention keeps a fresh installation's receipt outside the cluster:
// one create-only record per installation, read back before it counts.
// Only cmd/fresh-install, run by the protected pipeline job, uses it.
package retention

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// Object names one object in a bucket.
type Object struct{ Bucket, Name string }

// Store is the object store that holds the records. GCS implements it.
type Store interface {
	// Create writes data only if no live object has the name (if-generation-match=0).
	Create(ctx context.Context, o Object, data []byte) error
	// Generation returns the live generation, or ErrNotExist.
	Generation(ctx context.Context, o Object) (int64, error)
	// Read returns the content of exactly that generation.
	Read(ctx context.Context, o Object, generation int64) ([]byte, error)
	// Writable confirms the caller may create and read objects in the bucket, without writing.
	Writable(ctx context.Context, bucket string) error
}

// ErrNotExist is what a Store returns for an absent object.
var ErrNotExist = errors.New("object does not exist")

// Target is pinned by the protected pipeline job, never supplied by a fleet workload.
// Prefix is gs://<bucket>/<path>; the record is <path>/<cluster>/<fleet>/<installation>.json.
type Target struct {
	Store                                Store
	Prefix                               string
	ProjectID, PipelineID                string
	ClusterUID, FleetUID, InstallationID string
}

var uuid = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
var sha256hex = regexp.MustCompile("^[0-9a-f]{64}$")

// A bucket name and a path of plain segments, without a trailing slash.
var gsPrefix = regexp.MustCompile(`^gs://([a-z0-9][a-z0-9_.-]{1,61}[a-z0-9])/([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*)$`)
var errUnconfirmed = errors.New("installation record retention unconfirmed")

func positive(s string) bool {
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && n > 0 && strconv.FormatUint(n, 10) == s
}

func validUUID(s string) bool {
	return uuid.MatchString(s) && s != "00000000-0000-0000-0000-000000000000"
}

// Location returns the record's object. It depends only on the pinned target.
func (t Target) Location() (Object, error) {
	m := gsPrefix.FindStringSubmatch(t.Prefix)
	if m == nil {
		return Object{}, errUnconfirmed
	}
	for _, segment := range strings.Split(m[2], "/") {
		if segment == "." || segment == ".." {
			return Object{}, errUnconfirmed
		}
	}
	if !positive(t.ProjectID) || !positive(t.PipelineID) {
		return Object{}, errUnconfirmed
	}
	for _, id := range []string{t.ClusterUID, t.FleetUID, t.InstallationID} {
		if !validUUID(id) {
			return Object{}, errUnconfirmed
		}
	}
	return Object{Bucket: m[1], Name: m[2] + "/" + t.ClusterUID + "/" + t.FleetUID + "/" + t.InstallationID + ".json"}, nil
}

func (t Target) record(ctx context.Context, receiptUID, configSHA256 string) (Object, []byte, error) {
	if _, bounded := ctx.Deadline(); !bounded || ctx.Err() != nil || t.Store == nil || !validUUID(receiptUID) || !sha256hex.MatchString(configSHA256) {
		return Object{}, nil, errUnconfirmed
	}
	o, err := t.Location()
	if err != nil {
		return Object{}, nil, err
	}
	record, err := json.Marshal(map[string]string{
		"project_id": t.ProjectID, "pipeline_id": t.PipelineID, "receipt_uid": receiptUID, "config_sha256": configSHA256,
	})
	if err != nil {
		return Object{}, nil, errUnconfirmed
	}
	return o, append(record, '\n'), nil
}

// Verify only reads. The digest and receipt UID come from the receipt the job re-read.
func (t Target) Verify(ctx context.Context, receiptUID, configSHA256 string) error {
	o, record, err := t.record(ctx, receiptUID, configSHA256)
	if err != nil {
		return err
	}
	return t.verify(ctx, o, record)
}

// Retain creates the record once and reads it back. The name is stable, and
// neither the pipeline nor the receipt UID selects a new slot. A failed Create
// is still read back: the client retries a create-only write, so a lost
// response can end in a precondition failure over this very record. Only
// identical bytes, which carry this receipt's fresh UID, confirm it. Anything
// else, including another existing object, requires reconciliation.
func (t Target) Retain(ctx context.Context, receiptUID, configSHA256 string) error {
	o, record, err := t.record(ctx, receiptUID, configSHA256)
	if err != nil {
		return err
	}
	_ = t.Store.Create(ctx, o, record)
	return t.verify(ctx, o, record)
}

// CheckAbsent is the read-only pre-run: no record exists yet and the job may
// create and read one. It never writes.
func (t Target) CheckAbsent(ctx context.Context) error {
	o, err := t.Location()
	if _, bounded := ctx.Deadline(); err != nil || !bounded || ctx.Err() != nil || t.Store == nil {
		return errUnconfirmed
	}
	if _, err := t.Store.Generation(ctx, o); !errors.Is(err, ErrNotExist) {
		return errors.New("cannot confirm absence of a prior installation record")
	}
	if t.Store.Writable(ctx, o.Bucket) != nil {
		return errors.New("cannot confirm permission to create the installation record")
	}
	return nil
}

func (t Target) verify(ctx context.Context, o Object, record []byte) error {
	version, err := t.Store.Generation(ctx, o)
	if err != nil || version <= 0 {
		return errUnconfirmed
	}
	got, err := t.Store.Read(ctx, o, version)
	if err != nil || !bytes.Equal(got, record) {
		return errUnconfirmed
	}
	if again, err := t.Store.Generation(ctx, o); err != nil || again != version || ctx.Err() != nil {
		return errUnconfirmed
	}
	return nil
}

// Replacement evidence precedes approval. Keep the installation receipt
// slot free for the independently authorized restoring marker and bound config.
func (t Target) replacement(ctx context.Context) (Object, error) {
	o, err := t.Location()
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil || t.Store == nil || err != nil {
		return Object{}, errUnconfirmed
	}
	o.Name += ".replacement"
	return o, nil
}

func (t Target) CheckReplacementAbsent(ctx context.Context) error {
	o, err := t.replacement(ctx)
	if err != nil {
		return err
	}
	if _, err := t.Store.Generation(ctx, o); !errors.Is(err, ErrNotExist) {
		return errors.New("cannot confirm absence of prior replacement evidence")
	}
	return nil
}

// RetainReplacement never adopts a prior object, even on an ambiguous Create.
func (t Target) RetainReplacement(ctx context.Context, data []byte) error {
	o, err := t.replacement(ctx)
	if err != nil || len(data) == 0 || len(data) > maxRecord || t.Store.Create(ctx, o, data) != nil {
		return errUnconfirmed
	}
	return t.verify(ctx, o, data)
}

// VerifyReplacement compares the protected job's independent pins with the
// exact preparation record at a stable live generation.
func (t Target) VerifyReplacement(ctx context.Context, data []byte) error {
	o, err := t.replacement(ctx)
	if err != nil || len(data) == 0 || len(data) > maxRecord {
		return errUnconfirmed
	}
	return t.verify(ctx, o, data)
}
