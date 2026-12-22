// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package retention

import (
	"context"
	"errors"
	"hash/crc32"
	"io"
	"slices"

	"cloud.google.com/go/storage"
)

// maxRecord bounds a read-back. A record is a few hundred bytes.
const maxRecord = 4096

// GCS is the Store on Google Cloud Storage, through the official client and
// the job's application default credentials.
type GCS struct{ Client *storage.Client }

func (g GCS) Create(ctx context.Context, o Object, data []byte) error {
	w := g.Client.Bucket(o.Bucket).Object(o.Name).If(storage.Conditions{DoesNotExist: true}).NewWriter(ctx)
	w.ContentType = "application/json"
	w.CRC32C, w.SendCRC32C = crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli)), true
	_, err := w.Write(data)
	return errors.Join(err, w.Close())
}

func (g GCS) Generation(ctx context.Context, o Object) (int64, error) {
	attrs, err := g.Client.Bucket(o.Bucket).Object(o.Name).Attrs(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return 0, ErrNotExist
	}
	if err != nil {
		return 0, err
	}
	return attrs.Generation, nil
}

func (g GCS) Read(ctx context.Context, o Object, generation int64) ([]byte, error) {
	r, err := g.Client.Bucket(o.Bucket).Object(o.Name).Generation(generation).NewReader(ctx)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, maxRecord+1))
	if err == nil && len(data) > maxRecord {
		err = errors.New("oversized installation record")
	}
	return data, err
}

func (g GCS) Writable(ctx context.Context, bucket string) error {
	// Without list, GCS answers 403 rather than 404 for an absent object.
	want := []string{"storage.objects.create", "storage.objects.get", "storage.objects.list"}
	granted, err := g.Client.Bucket(bucket).IAM().TestPermissions(ctx, want)
	if err != nil {
		return err
	}
	for _, p := range want {
		if !slices.Contains(granted, p) {
			return errors.New("missing " + p)
		}
	}
	return nil
}
