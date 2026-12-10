package cli

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNativeZstSkipsSurviveARestartUntilTheFileChanges(t *testing.T) {
	store := t.TempDir()
	native := filepath.Join(t.TempDir(), "rollout.jsonl.zst")
	if err := os.WriteFile(native, []byte("not reproducible"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(native)
	if err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "deleted.jsonl.zst")
	first := &nativeZstFolder{store: store, diagnostics: io.Discard, skipped: loadNativeZstSkips(store)}
	first.skip(native, nativeZstIdentityOf(info))
	first.skip(gone, nativeZstIdentity{size: 1, modTime: 1})
	if err := first.saveSkips(map[string]struct{}{native: {}}); err != nil {
		t.Fatal(err)
	}

	// A new daemon leaves the unchanged file alone and forgot the one the
	// scan no longer saw.
	restarted := &nativeZstFolder{store: store, diagnostics: io.Discard, skipped: loadNativeZstSkips(store)}
	again, err := os.Lstat(native)
	if err != nil {
		t.Fatal(err)
	}
	if !restarted.skips(native, nativeZstIdentityOf(again)) {
		t.Fatal("an unchanged file that did not fold is tried again after a restart")
	}
	if _, ok := restarted.skipped[gone]; ok {
		t.Fatal("a file the scan no longer saw stayed remembered")
	}

	// A changed file is tried again.
	later := again.ModTime().Add(time.Second)
	if err := os.Chtimes(native, later, later); err != nil {
		t.Fatal(err)
	}
	changed, err := os.Lstat(native)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.skips(native, nativeZstIdentityOf(changed)) {
		t.Fatal("a changed file stayed skipped")
	}
	if _, ok := restarted.skipped[native]; ok {
		t.Fatal("a changed file stayed remembered")
	}

	// And so is an unchanged one once the retry interval has passed.
	restarted.skipped[native] = nativeZstSkip{identity: nativeZstIdentityOf(changed), at: time.Now().Add(-nativeZstSkipRetry)}
	if restarted.skips(native, nativeZstIdentityOf(changed)) {
		t.Fatal("a skip outlived its retry interval")
	}
}

func TestNativeZstSkipsIgnoreAnUnreadableFile(t *testing.T) {
	store := t.TempDir()
	directory := filepath.Join(store, "native-zst")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, nativeZstSkipFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if skipped := loadNativeZstSkips(store); len(skipped) != 0 {
		t.Fatalf("a damaged skip file was trusted: %v", skipped)
	}
}
