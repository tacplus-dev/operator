// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"os"
	"path/filepath"
)

// Run once on a freshly provisioned mount, then again on a read-only remount.
// Refuse even an empty existing kernel directory on the creating pass.
func replacementDirectory(root string, create bool) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			return errors.New("unexpected replacement entry")
		}
		switch entry.Name() {
		case "lost+found":
			if files, err := os.ReadDir(filepath.Join(root, entry.Name())); err != nil || len(files) != 0 {
				return errors.New("unexpected recovered files")
			}
		case "kernel":
			if create {
				return errors.New("existing kernel directory")
			}
		default:
			return errors.New("unexpected replacement directory")
		}
	}
	dir := filepath.Join(root, "kernel")
	if create {
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		probe, err := os.CreateTemp(dir, ".probe-")
		if err != nil {
			return err
		}
		_, err = probe.WriteString("probe")
		if err := errors.Join(err, probe.Sync(), probe.Close()); err != nil {
			return err
		}
		if err := os.Remove(probe.Name()); err != nil {
			return err
		}
		for _, path := range []string{dir, root} {
			d, err := os.Open(path)
			if err != nil {
				return err
			}
			if err := errors.Join(d.Sync(), d.Close()); err != nil {
				return err
			}
		}
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return errors.New("missing replacement directory")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		return errors.New("expected empty replacement directory")
	}
	return nil
}
