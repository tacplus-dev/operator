// Copyright (c) 2026 Jody Scott
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReplacementDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "kernel")
	if replacementDirectory(root, false) == nil {
		t.Fatal("verified absent directory")
	}
	if err := os.Mkdir(filepath.Join(root, "lost+found"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := replacementDirectory(root, true); err != nil {
		t.Fatal(err)
	}
	if err := replacementDirectory(root, false); err != nil {
		t.Fatal(err)
	}
	if replacementDirectory(root, true) == nil {
		t.Fatal("adopted existing directory")
	}
	if err := os.WriteFile(filepath.Join(dir, ".hidden"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if replacementDirectory(root, false) == nil {
		t.Fatal("accepted hidden data")
	}
	for _, name := range []string{"kernel", "other", "lost+found"} {
		root := t.TempDir()
		if err := os.Symlink(t.TempDir(), filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
		if replacementDirectory(root, true) == nil || replacementDirectory(root, false) == nil {
			t.Fatal("accepted symlink", name)
		}
	}
}

func TestReplacementUnexpectedContents(t *testing.T) {
	for _, name := range []string{"other", "lost+found"} {
		root := t.TempDir()
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "data"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if replacementDirectory(root, true) == nil {
			t.Fatal("accepted foreign data")
		}
		if _, err := os.Stat(filepath.Join(root, "kernel")); !os.IsNotExist(err) {
			t.Fatal("wrote to suspect mount")
		}
	}
}
