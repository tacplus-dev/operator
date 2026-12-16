package bootstrap

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOperatorNamespaceProjection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "namespace")
	if got, err := operatorNamespace(path, false); err != nil || got != "schematic-operator" {
		t.Fatalf("outside pod: namespace %q, error %v", got, err)
	}
	if got, err := operatorNamespace(path, true); err == nil {
		t.Fatalf("missing pod projection silently selected %q", got)
	}
	if err := os.WriteFile(path, []byte(" \n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := operatorNamespace(path, true); err == nil {
		t.Fatalf("empty pod projection silently selected %q", got)
	}
	if err := os.WriteFile(path, []byte("tac-seatrials\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := operatorNamespace(path, true); err != nil || got != "tac-seatrials" {
		t.Fatalf("operator namespace = %q", got)
	}
}
