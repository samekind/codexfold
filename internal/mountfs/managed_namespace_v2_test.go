package mountfs

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/samekind/codexfold/internal/vfs"
)

func writeNamespaceJSON(t *testing.T, store string, value any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(store, "fs"), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "fs", "namespace.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readNamespaceJSON(t *testing.T, store string) managedNamespace {
	t.Helper()
	n, err := readManagedNamespace(store)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestManagedNamespaceUpgradesVersionOneHiddenEntries(t *testing.T) {
	store := t.TempDir()
	writeNamespaceJSON(t, store, map[string]any{
		"version": 1,
		"names": map[string]any{
			"renamed": map[string]any{"path": "", "origin": "/sessions/a.jsonl"},
			"plain":   map[string]any{"path": "", "origin": "/sessions/b.jsonl"},
			"visible": map[string]any{"path": "/sessions/c.jsonl", "origin": "/sessions/c.jsonl"},
		},
	})
	// The daemon last published "renamed" at a later path than its origin.
	ackDir := filepath.Join(store, "fs", "sessions", "renamed")
	if err := os.MkdirAll(ackDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ackDir, "mounted.json"), []byte(`{"generation":3,"route":"/archived_sessions/a.jsonl"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f := NewCanonical()
	f.SetNativeRoot(t.TempDir())
	if err := f.SetManagedStore(store); err != nil {
		t.Fatal(err)
	}
	n := readNamespaceJSON(t, store)
	if n.Version != managedNamespaceVersion {
		t.Fatalf("version = %d, want %d", n.Version, managedNamespaceVersion)
	}
	if got := n.Names["renamed"].Last; got != "/archived_sessions/a.jsonl" {
		t.Fatalf("renamed hidden entry Last = %q, want the acknowledged route", got)
	}
	if got := n.Names["plain"].Last; got != "/sessions/b.jsonl" {
		t.Fatalf("plain hidden entry Last = %q, want Origin", got)
	}
	if got := n.Names["visible"]; got.Last != "" || got.Path != "/sessions/c.jsonl" {
		t.Fatalf("visible entry changed: %+v", got)
	}
}

func TestManagedNamespaceRejectsSessionBothNamedAndUnresolved(t *testing.T) {
	store := t.TempDir()
	writeNamespaceJSON(t, store, map[string]any{
		"version": 2,
		"names":   map[string]any{"x": map[string]any{"path": "/sessions/x.jsonl", "origin": "/sessions/x.jsonl"}},
		"unresolved": map[string]any{
			"x": map[string]any{"candidates": []string{"/sessions/y.jsonl"}, "reason": "test", "detected_at": "now"},
		},
	})
	if _, err := readManagedNamespace(store); err == nil {
		t.Fatal("a session both named and unresolved must be rejected")
	}
}

func TestHideManagedNameKeepsTheLastVisiblePath(t *testing.T) {
	n := newManagedNamespace()
	n.Names["moved"] = managedName{Path: "/archived_sessions/a.jsonl", Origin: "/sessions/a.jsonl"}
	hideManagedName(&n, "moved", "/archived_sessions/a.jsonl")
	if got := n.Names["moved"]; got.Path != "" || got.Last != "/archived_sessions/a.jsonl" || got.Origin != "/sessions/a.jsonl" {
		t.Fatalf("moved entry = %+v", got)
	}
	if got := n.Names["moved"].hiddenRoute(); got != "/archived_sessions/a.jsonl" {
		t.Fatalf("hidden route = %q", got)
	}
	// A legacy session with no entry is recorded at the unlinked path.
	hideManagedName(&n, "legacy", "/sessions/l.jsonl")
	if got := n.Names["legacy"]; got.Path != "" || got.Last != "/sessions/l.jsonl" || got.Origin != "/sessions/l.jsonl" {
		t.Fatalf("legacy entry = %+v", got)
	}
	// Hiding an already hidden entry again (open-unlink, then the final unlink
	// of the temporary name) keeps the first path.
	hideManagedName(&n, "legacy", "/sessions/.nfs.123")
	if got := n.Names["legacy"].Last; got != "/sessions/l.jsonl" {
		t.Fatalf("Last after second hide = %q", got)
	}
}

func TestUnlinkOfLegacySessionRecordsHiddenEntry(t *testing.T) {
	f, store, _, route, _ := namespaceFixture(t)
	f.SetSessionDeletionPublisher(func(vfs.SessionState, string) error { return nil })
	if errno := f.Unlink(route); errno != 0 {
		t.Fatalf("unlink: %v", errno)
	}
	n := readNamespaceJSON(t, store)
	entry, ok := n.Names["user-thread"]
	if !ok || entry.Path != "" || entry.Last != route {
		t.Fatalf("legacy unlink entry = %+v (present %t)", entry, ok)
	}
}

func TestForgetManagedNameRemovesEntry(t *testing.T) {
	f, store, _, route, _ := namespaceFixture(t)
	f.mu.Lock()
	n := f.cloneManagedNamespaceLocked()
	n.Names["user-thread"] = managedName{Path: route, Origin: route}
	n.Unresolved["other"] = RouteConflict{Candidates: []string{"/sessions/z.jsonl"}, Reason: "test"}
	if err := f.publishManagedNamespaceLocked(n); err != nil {
		f.mu.Unlock()
		t.Fatal(err)
	}
	f.mu.Unlock()
	if err := f.ForgetManagedName("user-thread"); err != nil {
		t.Fatal(err)
	}
	if err := f.ForgetManagedName("other"); err != nil {
		t.Fatal(err)
	}
	got := readNamespaceJSON(t, store)
	if _, ok := got.Names["user-thread"]; ok {
		t.Fatal("named entry survived ForgetManagedName")
	}
	if _, ok := got.Unresolved["other"]; ok {
		t.Fatal("unresolved entry survived ForgetManagedName")
	}
}

// Where the platform has no file object id, a cleanup replay must not remove a
// different file that happens to have the same size and mtime.
func TestCleanupReplayWithoutObjectIDNeedsMatchingContent(t *testing.T) {
	for _, recorded := range []string{"", "0000000000000000000000000000000000000000000000000000000000000000"} {
		store, native := t.TempDir(), t.TempDir()
		route := "/sessions/replacement.jsonl"
		path := nativePathFromRoot(native, route)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("a different file\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		writeNamespaceJSON(t, store, map[string]any{
			"version": 2, "names": map[string]any{},
			"cleanup": map[string]any{route: map[string]any{"object_id": "", "size": info.Size(), "mod_time_ns": info.ModTime().UnixNano(), "sha256": recorded}},
		})
		f := NewCanonical()
		f.SetNativeRoot(native)
		_ = f.SetManagedStore(store)
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("cleanup replay with recorded sha %q removed a file it could not identify: %v", recorded, err)
		}
	}
}

func TestMoveReplayWithoutObjectIDTrustsOnlyTheSourcesAbsence(t *testing.T) {
	store, native := t.TempDir(), t.TempDir()
	source, target := "/sessions/a.jsonl", "/sessions/b.jsonl"
	for _, route := range []string{source, target} {
		path := nativePathFromRoot(native, route)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(route+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeNamespaceJSON(t, store, map[string]any{
		"version": 2, "names": map[string]any{},
		"move": map[string]any{"source": source, "target": target, "object_id": ""},
	})
	f := NewCanonical()
	f.SetNativeRoot(native)
	if err := f.SetManagedStore(store); err != nil {
		t.Fatal(err)
	}
	n := readNamespaceJSON(t, store)
	if n.Move != nil || n.Native[target] {
		t.Fatalf("a rename whose source still exists was replayed as done: %+v", n)
	}
}

func TestPublishRouteBackfillLeavesANativeFileVisible(t *testing.T) {
	f, store, native, _, _ := namespaceFixture(t)
	route := "/sessions/2026/11/16/rollout-legacy.jsonl"
	path := nativePathFromRoot(native, route)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.PublishRouteBackfill(map[string]string{"legacy": route}, nil, true); err != nil {
		t.Fatal(err)
	}
	n := readNamespaceJSON(t, store)
	if _, named := n.Names["legacy"]; named {
		t.Fatal("backfill published a route a native file occupies")
	}
	if _, unresolved := n.Unresolved["legacy"]; !unresolved {
		t.Fatalf("occupied backfill route was not recorded as unresolved: %+v", n.Unresolved)
	}
}

func TestMoveReplayWithoutObjectIDRequiresTheRecordedContent(t *testing.T) {
	for _, match := range []bool{true, false} {
		store, native := t.TempDir(), t.TempDir()
		source, target := "/sessions/tmp.jsonl", "/sessions/b.jsonl"
		content := []byte("moved content\n")
		path := nativePathFromRoot(native, target)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		written := content
		if !match {
			written = []byte("another file!\n")
		}
		if err := os.WriteFile(path, written, 0o600); err != nil {
			t.Fatal(err)
		}
		digest, err := hashNativeFile(path)
		if err != nil {
			t.Fatal(err)
		}
		recorded := digest
		if !match {
			recorded = "0000000000000000000000000000000000000000000000000000000000000000"
		}
		writeNamespaceJSON(t, store, map[string]any{
			"version": 2, "names": map[string]any{},
			"move": map[string]any{"source": source, "target": target, "object_id": "", "sha256": recorded},
		})
		f := NewCanonical()
		f.SetNativeRoot(native)
		err = f.SetManagedStore(store)
		if match {
			if err != nil {
				t.Fatalf("matching target was not accepted as the moved file: %v", err)
			}
			if n := readNamespaceJSON(t, store); n.Move != nil || !n.Native[target] {
				t.Fatalf("matching move not applied: %+v", n)
			}
		} else if err == nil {
			t.Fatal("a target with different content was accepted as the moved file")
		}
	}
}

func TestRetryNativeCleanupsDropsACleanupWhoseFileChanged(t *testing.T) {
	f, store, native, _, _ := namespaceFixture(t)
	route := "/sessions/restored.jsonl"
	path := nativePathFromRoot(native, route)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("restored by a rollback\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	n := f.cloneManagedNamespaceLocked()
	n.Cleanup[route] = nativeRenameCleanup{ObjectID: "native:0:0", Size: 1, ModTime: 1}
	if err := f.publishManagedNamespaceLocked(n); err != nil {
		f.mu.Unlock()
		t.Fatal(err)
	}
	f.mu.Unlock()
	if err := f.RetryNativeCleanups(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("a different file was removed: %v", err)
	}
	if got := readNamespaceJSON(t, store); len(got.Cleanup) != 0 {
		t.Fatalf("stale cleanup kept: %+v", got.Cleanup)
	}
}

func TestDemoteIfShadowingKeepsANewNativeFileVisible(t *testing.T) {
	f, store, native, _, _ := namespaceFixture(t)
	route := "/sessions/published-not-mounted.jsonl"
	f.mu.Lock()
	n := f.cloneManagedNamespaceLocked()
	n.Names["legacy"] = managedName{Path: route, Origin: route}
	if err := f.publishManagedNamespaceLocked(n); err != nil {
		f.mu.Unlock()
		t.Fatal(err)
	}
	f.mu.Unlock()
	path := nativePathFromRoot(native, route)
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	demoted, err := f.DemoteIfShadowing("legacy")
	if err != nil || !demoted {
		t.Fatalf("demoted=%t err=%v", demoted, err)
	}
	got := readNamespaceJSON(t, store)
	if _, named := got.Names["legacy"]; named {
		t.Fatal("entry still named over a native file")
	}
	if _, unresolved := got.Unresolved["legacy"]; !unresolved {
		t.Fatal("demoted entry not recorded as unresolved")
	}
}

// While restore-all runs, a replacement fold that reaches its publication
// gives up: what it prepared is discarded, its reservation is released and
// the replacement stays an ordinary native file.
func TestReplacementFoldPausedForRestoreReleasesWhatItPrepared(t *testing.T) {
	f, store, native, route, _ := namespaceFixture(t)
	content := []byte("{\"replacement\":true}\n")
	namespaceNativeReplacement(t, f, route, content)
	var discarded []string
	f.SetFoldPaused(func() bool { return true })
	f.SetPreparedDiscard(func(id string) error {
		discarded = append(discarded, id)
		return nil
	})
	if err := f.FoldNativeReplacements(context.Background(), namespacePrepare(t, store)); err != nil {
		t.Fatal(err)
	}
	if len(discarded) != 1 {
		t.Fatalf("prepared materials discarded for %v, want one id", discarded)
	}
	n := readNamespaceJSON(t, store)
	if _, still := n.Names[discarded[0]]; still {
		t.Fatal("reservation kept after the paused fold gave up")
	}
	if !n.Native[route] {
		t.Fatal("replacement no longer recorded as native")
	}
	if got, err := os.ReadFile(nativePathFromRoot(native, route)); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("native replacement changed: %v %q", err, got)
	}
}

// A native path that cannot be inspected for a moment is not a conflict: the
// backfill leaves the state for a later reload and does not claim completion.
func TestPublishRouteBackfillDefersAnUninspectablePath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f, store, native, _, _ := namespaceFixture(t)
	route := "/sessions/2026/11/16/rollout-legacy.jsonl"
	parent := filepath.Dir(nativePathFromRoot(native, route))
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	if err := f.PublishRouteBackfill(map[string]string{"legacy": route}, nil, true); err != nil {
		t.Fatal(err)
	}
	n := readNamespaceJSON(t, store)
	if _, named := n.Names["legacy"]; named {
		t.Fatal("published a route whose native path could not be inspected")
	}
	if _, unresolved := n.Unresolved["legacy"]; unresolved {
		t.Fatal("a transient inspection error was recorded as a permanent conflict")
	}
	if n.Complete {
		t.Fatal("backfill claimed completion with a state left undecided")
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.PublishRouteBackfill(map[string]string{"legacy": route}, nil, true); err != nil {
		t.Fatal(err)
	}
	n = readNamespaceJSON(t, store)
	if n.Names["legacy"].Path != route || !n.Complete {
		t.Fatalf("retry did not name the state: %+v complete=%t", n.Names["legacy"], n.Complete)
	}
}
