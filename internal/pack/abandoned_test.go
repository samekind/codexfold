package pack

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/samekind/codexfold/internal/storage"
)

func TestRemoveAbandonedBuildsRemovesOnlyUnfinishedBuildDirectories(t *testing.T) {
	store := t.TempDir()
	mustWrite := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	staging := filepath.Join(store, "packs", ".generation-123")
	references := filepath.Join(store, ".pack-references-456")
	current := filepath.Join(store, "packs", "gen-789")
	mustWrite(filepath.Join(staging, "pack-000001.pack"))
	mustWrite(filepath.Join(references, "references.sqlite"))
	mustWrite(filepath.Join(current, "pack-000001.pack"))
	mustWrite(filepath.Join(store, "packs", "CURRENT"))
	mustWrite(filepath.Join(store, "packs", ".CURRENT-tmp"))

	lock, err := storage.AcquireOperationLock(store, "objects")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveAbandonedBuilds(store); !errors.Is(err, storage.ErrOperationLockHeld) {
		t.Fatalf("a running build's directories must be left alone: err=%v", err)
	}
	if _, err := os.Stat(staging); err != nil {
		t.Fatalf("staging generation removed while the lock was held: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}

	removed, err := RemoveAbandonedBuilds(store)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 2 {
		t.Fatalf("removed = %v, want the staging generation and the reference index", removed)
	}
	for _, path := range []string{staging, references} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s still exists: %v", path, err)
		}
	}
	for _, path := range []string{current, filepath.Join(store, "packs", "CURRENT"), filepath.Join(store, "packs", ".CURRENT-tmp")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s was removed: %v", path, err)
		}
	}
}
