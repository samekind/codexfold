package fold

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Callers decide from this list what may be deleted: a file that vanishes
// while it is read must not make a partial list look complete.
func TestWalkManifestPathsReportsAFileThatVanished(t *testing.T) {
	store := t.TempDir()
	visited := 0
	if err := WalkManifestPaths(store, func(string) error { visited++; return nil }); err != nil || visited != 0 {
		t.Fatalf("a store without manifests = %d, %v", visited, err)
	}
	directory := filepath.Join(store, "manifests")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.json", "b.json", "c.json"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	err := WalkManifestPaths(store, func(path string) error {
		_ = os.Remove(filepath.Join(directory, "b.json"))
		_, err := os.ReadFile(path)
		return err
	})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a walk that missed a file = %v", err)
	}
}
