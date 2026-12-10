package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/samekind/codexfold/internal/codex"
	"github.com/samekind/codexfold/internal/mountfs"
	"github.com/samekind/codexfold/internal/nativezst"
	"github.com/samekind/codexfold/internal/vfs"
	"runtime"
	"sync/atomic"
	"time"
)

// setManagedRouteForTest writes a namespace entry the way the daemon would
// after the backfill, so tests can move a route without a running daemon.
func setManagedRouteForTest(t *testing.T, store, sessionID, route string) {
	t.Helper()
	path := filepath.Join(store, "fs", "namespace.json")
	namespace := map[string]any{"version": 2, "names": map[string]any{}}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &namespace); err != nil {
			t.Fatal(err)
		}
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	names, _ := namespace["names"].(map[string]any)
	if names == nil {
		names = map[string]any{}
	}
	entry := map[string]any{"path": route, "origin": route}
	if route == "" {
		// Hidden, as after an unlink: keep a valid origin.
		previous, _ := names[sessionID].(map[string]any)
		origin, _ := previous["origin"].(string)
		if origin == "" {
			origin = "/sessions/hidden-" + sessionID + ".jsonl"
		}
		entry = map[string]any{"path": "", "origin": origin, "last": origin}
	}
	names[sessionID] = entry
	namespace["names"] = names
	namespace["version"] = 2
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(namespace)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeManifestRouteFixture(t *testing.T, store, sessionID, rolloutPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(store, "fs", "sessions", sessionID), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store, "manifests", sessionID+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{
		"version": 1, "kind": "fold-v1", "created_at": "2026-11-01T00:00:00Z",
		"session": map[string]any{"id": sessionID, "rollout_path": rolloutPath, "archived": false},
		"source":  map[string]any{"bytes": 1, "sha256": "x"},
		"parts":   []any{},
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestManifestRolloutPathReadsOnlyTheSessionBlock(t *testing.T) {
	store := t.TempDir()
	writeManifestRouteFixture(t, store, "abc", "/home/u/.codex/sessions/2026/11/16/rollout-abc.jsonl")
	path, err := manifestRolloutPath(store, "abc")
	if err != nil || path != "/home/u/.codex/sessions/2026/11/16/rollout-abc.jsonl" {
		t.Fatalf("manifest rollout path = %q err=%v", path, err)
	}
	if _, err := manifestRolloutPath(store, "other"); err == nil {
		t.Fatal("a missing manifest must be an error")
	}
}

// The 2026-11-19 incident: the daemon followed Codex onto a continuation file
// and acknowledged that route, while Codex's own continuation file sits in the
// native tree at the same path. The backfill must put the folded history back
// at the path it was folded from and leave the native continuation visible.
func TestRouteBackfillRestoresFoldedHistoryShadowingACodexContinuation(t *testing.T) {
	home := t.TempDir()
	mount := filepath.Join(home, "fold-fs")
	store := filepath.Join(home, "fold-store")
	nativeRoot := filepath.Join(home, "fold-native")
	original := "/sessions/2026/11/16/rollout-2026-11-16T16-01-40-thread.jsonl"
	continuation := "/sessions/2026/11/19/rollout-2026-11-19T01-04-50-thread_new.jsonl"
	writeManifestRouteFixture(t, store, "thread", homeRolloutPath(home, original))
	if err := os.MkdirAll(filepath.Join(store, "fs", "sessions", "thread"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeMountAcknowledgement(store, "thread", 3, continuation); err != nil {
		t.Fatal(err)
	}
	native := filepath.Join(nativeRoot, filepath.FromSlash(continuation[1:]))
	if err := os.MkdirAll(filepath.Dir(native), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(native, []byte("{\"ordinal\":18183}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	states := []vfs.SessionState{{SessionID: "thread", Generation: 3}}
	plan := planRouteBackfill(home, mount, store, nativeRoot, mountfs.ManagedNamespaceSnapshot{Routes: map[string]string{}}, states)
	if len(plan.Decisions) != 1 || plan.Decisions[0].Route != original || !plan.Complete {
		t.Fatalf("backfill plan = %+v", plan)
	}
}

func TestRouteBackfillLeavesAnOccupiedRouteUnresolved(t *testing.T) {
	home := t.TempDir()
	mount := filepath.Join(home, "fold-fs")
	store := filepath.Join(home, "fold-store")
	nativeRoot := filepath.Join(home, "fold-native")
	route := "/sessions/2026/11/16/rollout-thread.jsonl"
	writeManifestRouteFixture(t, store, "thread", homeRolloutPath(home, route))
	native := filepath.Join(nativeRoot, filepath.FromSlash(route[1:]))
	if err := os.MkdirAll(filepath.Dir(native), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(native, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := planRouteBackfill(home, mount, store, nativeRoot, mountfs.ManagedNamespaceSnapshot{Routes: map[string]string{}}, []vfs.SessionState{{SessionID: "thread"}})
	if len(plan.Decisions) != 1 || !plan.Decisions[0].Unresolved || plan.Decisions[0].Route != "" {
		t.Fatalf("occupied route plan = %+v", plan)
	}
	if !plan.Complete {
		t.Fatal("an unresolved state is accounted for; the backfill is complete")
	}
}

func TestRouteBackfillDefersAnInterruptedMigration(t *testing.T) {
	home := t.TempDir()
	mount := filepath.Join(home, "fold-fs")
	store := filepath.Join(home, "fold-store")
	nativeRoot := filepath.Join(home, "fold-native")
	route := "/sessions/2026/11/16/rollout-thread.jsonl"
	writeManifestRouteFixture(t, store, "thread", homeRolloutPath(home, route))
	native := filepath.Join(nativeRoot, filepath.FromSlash(route[1:]))
	if err := os.MkdirAll(filepath.Dir(native), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(native, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeMountAcknowledgement(store, "thread", 1, route); err != nil {
		t.Fatal(err)
	}
	retained := filepath.Join(store, "fs", "snapshots", "thread", "native.jsonl")
	source, err := hashPath(native)
	if err != nil {
		t.Fatal(err)
	}
	state := vfs.SessionState{SessionID: "thread", Generation: 1, NativeSnapshot: vfs.NativeFile{Path: retained, Bytes: source.Bytes, SHA256: source.SHA256}}
	plan := planRouteBackfill(home, mount, store, nativeRoot, mountfs.ManagedNamespaceSnapshot{Routes: map[string]string{}}, []vfs.SessionState{state})
	if len(plan.Decisions) != 1 || !plan.Decisions[0].Deferred || plan.Complete {
		t.Fatalf("interrupted migration plan = %+v", plan)
	}
	// A different file at the folded-from path is not that migration's source:
	// the session is unresolved, never deferred forever.
	if err := os.WriteFile(native, []byte("{\"other\":true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan = planRouteBackfill(home, mount, store, nativeRoot, mountfs.ManagedNamespaceSnapshot{Routes: map[string]string{}}, []vfs.SessionState{state})
	if len(plan.Decisions) != 1 || !plan.Decisions[0].Unresolved || !plan.Complete {
		t.Fatalf("replaced source plan = %+v", plan)
	}
}

func TestRouteBackfillLeavesAPathClaimedByTwoSessionsUnresolved(t *testing.T) {
	home := t.TempDir()
	mount := filepath.Join(home, "fold-fs")
	store := filepath.Join(home, "fold-store")
	route := "/sessions/2026/11/16/rollout-shared.jsonl"
	writeManifestRouteFixture(t, store, "older", homeRolloutPath(home, route))
	writeManifestRouteFixture(t, store, "newer", homeRolloutPath(home, route))
	plan := planRouteBackfill(home, mount, store, filepath.Join(home, "fold-native"), mountfs.ManagedNamespaceSnapshot{Routes: map[string]string{}},
		[]vfs.SessionState{{SessionID: "older"}, {SessionID: "newer"}})
	if len(plan.Decisions) != 2 || !plan.Decisions[0].Unresolved || !plan.Decisions[1].Unresolved {
		t.Fatalf("shared path plan = %+v", plan)
	}
}

func TestRouteBackfillWaitsForUnreadableStates(t *testing.T) {
	home := t.TempDir()
	store := filepath.Join(home, "fold-store")
	plan := planRouteBackfill(home, filepath.Join(home, "fold-fs"), store, filepath.Join(home, "fold-native"), mountfs.ManagedNamespaceSnapshot{Routes: map[string]string{}},
		nil, routeBackfillExtras{Issues: []vfs.SessionStateIssue{{SessionID: "broken"}}})
	if len(plan.Decisions) != 1 || !plan.Decisions[0].Deferred || plan.Complete {
		t.Fatalf("unreadable state plan = %+v", plan)
	}
}

func TestRouteBackfillIgnoresAnUnsafeAcknowledgedRoute(t *testing.T) {
	home := t.TempDir()
	store := filepath.Join(home, "fold-store")
	if err := os.MkdirAll(filepath.Join(store, "fs", "sessions", "thread"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "fs", "sessions", "thread", "mounted.json"), []byte(`{"generation":1,"route":"/fold-store/fs/fallbacks/x.jsonl"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := planRouteBackfill(home, filepath.Join(home, "fold-fs"), store, filepath.Join(home, "fold-native"), mountfs.ManagedNamespaceSnapshot{Routes: map[string]string{}},
		[]vfs.SessionState{{SessionID: "thread", Generation: 1}})
	if len(plan.Decisions) != 1 || plan.Decisions[0].Route != "" || !plan.Decisions[0].Unresolved {
		t.Fatalf("unsafe acknowledgement plan = %+v", plan)
	}
}

func TestRouteBackfillFallsBackToAFreeAcknowledgedRoute(t *testing.T) {
	home := t.TempDir()
	mount := filepath.Join(home, "fold-fs")
	store := filepath.Join(home, "fold-store")
	nativeRoot := filepath.Join(home, "fold-native")
	original := "/sessions/2026/07/25/rollout-thread.jsonl"
	archived := "/archived_sessions/rollout-thread.jsonl"
	writeManifestRouteFixture(t, store, "thread", homeRolloutPath(home, original))
	// Another managed file already owns the original path.
	snapshot := mountfs.ManagedNamespaceSnapshot{Routes: map[string]string{"other": original}}
	if err := writeMountAcknowledgement(store, "thread", 2, archived); err != nil {
		t.Fatal(err)
	}
	plan := planRouteBackfill(home, mount, store, nativeRoot, snapshot, []vfs.SessionState{{SessionID: "thread", Generation: 2}})
	if len(plan.Decisions) != 1 || plan.Decisions[0].Route != archived {
		t.Fatalf("fallback plan = %+v", plan)
	}
}

func TestManagedRouteSessionsUseOnlyCodexFoldRecords(t *testing.T) {
	home := t.TempDir()
	mount := filepath.Join(home, "fold-fs")
	store := filepath.Join(home, "fold-store")
	writeManifestRouteFixture(t, store, "legacy", homeRolloutPath(home, "/sessions/legacy.jsonl"))
	setManagedRouteForTest(t, store, "named", "/archived_sessions/named.jsonl")
	setManagedRouteForTest(t, store, "hidden", "")
	states := []vfs.SessionState{{SessionID: "legacy"}, {SessionID: "named"}, {SessionID: "hidden"}}
	sessions, err := managedRouteSessions(home, mount, store, states)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, session := range sessions {
		got[session.ID] = session.RolloutPath
	}
	want := map[string]string{
		"legacy": homeRolloutPath(home, "/sessions/legacy.jsonl"),
		"named":  homeRolloutPath(home, "/archived_sessions/named.jsonl"),
	}
	if len(got) != len(want) || got["legacy"] != want["legacy"] || got["named"] != want["named"] {
		t.Fatalf("route sessions = %v, want %v", got, want)
	}
	if _, err := managedRouteOf(home, mount, store, "hidden"); err == nil {
		t.Fatal("a hidden session has no route")
	}
	var _ = codex.ErrSessionNotFound
}

// A stale acknowledgement (the 2026-11-19 route-follow) must not hand one
// session's folded-from path to another.
func TestRouteBackfillAcknowledgementCannotTakeAnotherSessionsPath(t *testing.T) {
	home := t.TempDir()
	mount := filepath.Join(home, "fold-fs")
	store := filepath.Join(home, "fold-store")
	nativeRoot := filepath.Join(home, "fold-native")
	xOrigin := "/sessions/2026/11/16/rollout-x.jsonl"
	yOrigin := "/sessions/2026/11/18/rollout-y.jsonl"
	writeManifestRouteFixture(t, store, "x", homeRolloutPath(home, xOrigin))
	writeManifestRouteFixture(t, store, "y", homeRolloutPath(home, yOrigin))
	occupied := filepath.Join(nativeRoot, filepath.FromSlash(xOrigin[1:]))
	if err := os.MkdirAll(filepath.Dir(occupied), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(occupied, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeMountAcknowledgement(store, "x", 1, yOrigin); err != nil {
		t.Fatal(err)
	}
	plan := planRouteBackfill(home, mount, store, nativeRoot, mountfs.ManagedNamespaceSnapshot{Routes: map[string]string{}},
		[]vfs.SessionState{{SessionID: "x", Generation: 1}, {SessionID: "y", Generation: 1}})
	decisions := map[string]routeBackfillDecision{}
	for _, decision := range plan.Decisions {
		decisions[decision.SessionID] = decision
	}
	if decisions["x"].Route != "" || !decisions["x"].Unresolved {
		t.Fatalf("x = %+v, want unresolved", decisions["x"])
	}
	if decisions["y"].Route != yOrigin {
		t.Fatalf("y = %+v, want its own folded-from path", decisions["y"])
	}
}

func TestRouteBackfillWaitsForARegisteredStateThatIsMissing(t *testing.T) {
	home := t.TempDir()
	plan := planRouteBackfill(home, filepath.Join(home, "fold-fs"), filepath.Join(home, "fold-store"), filepath.Join(home, "fold-native"),
		mountfs.ManagedNamespaceSnapshot{Routes: map[string]string{}}, nil, routeBackfillExtras{Registered: []string{"absent"}})
	if len(plan.Decisions) != 1 || !plan.Decisions[0].Deferred || plan.Complete {
		t.Fatalf("missing registered state plan = %+v", plan)
	}
}

func TestManagedObjectGoneNeedsPositiveEvidence(t *testing.T) {
	store := t.TempDir()
	mkdir := func(path string) {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mkdir(filepath.Join(store, "fs", "sessions", "live"))
	mkdir(filepath.Join(store, "fs", "retired", "retired-123"))
	mkdir(filepath.Join(store, "fs", "deletion-purges"))
	if err := os.WriteFile(filepath.Join(store, "fs", "deletion-purges", "purged.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		id         string
		hidden     bool
		registered bool
		want       bool
	}{
		{"live", false, false, false},
		{"retired", false, false, true},
		{"purged", true, false, true},
		{"vanished", false, false, false},
		{"vanished", true, false, true},
		{"retired", false, true, false},
	}
	for _, c := range cases {
		if got := managedObjectGone(store, c.id, c.hidden, c.registered); got != c.want {
			t.Fatalf("managedObjectGone(%s, hidden=%t, registered=%t) = %t, want %t", c.id, c.hidden, c.registered, got, c.want)
		}
	}
}

func TestRouteFromRolloutPathIgnoresWhereTheMountIs(t *testing.T) {
	for path, want := range map[string]string{
		"/Users/u/.codex/sessions/2026/11/16/rollout-a.jsonl":       "/sessions/2026/11/16/rollout-a.jsonl",
		"/Volumes/X/custom-mount/archived_sessions/rollout-b.jsonl": "/archived_sessions/rollout-b.jsonl",
		"/Users/u/.codex/fold-native/sessions/2026/rollout-c.jsonl": "/sessions/2026/rollout-c.jsonl",
		"/Users/u/elsewhere/rollout-d.jsonl":                        "",
		// Ambiguous: two possible split points, so no guess is made.
		"/Users/u/.codex/fold-native/sessions/project/sessions/e.jsonl": "",
	} {
		if got := routeFromRolloutPath(path); got != want {
			t.Fatalf("routeFromRolloutPath(%s) = %q, want %q", path, got, want)
		}
	}
}

// A session whose state cannot be read right now still owns its folded-from
// path: another session's stale acknowledgement must not take it.
func TestRouteBackfillCountsSessionsWhoseStateIsUnreadable(t *testing.T) {
	home := t.TempDir()
	mount := filepath.Join(home, "fold-fs")
	store := filepath.Join(home, "fold-store")
	nativeRoot := filepath.Join(home, "fold-native")
	xOrigin := "/sessions/2026/11/16/rollout-x.jsonl"
	yOrigin := "/sessions/2026/11/18/rollout-y.jsonl"
	writeManifestRouteFixture(t, store, "x", homeRolloutPath(home, xOrigin))
	writeManifestRouteFixture(t, store, "y", homeRolloutPath(home, yOrigin))
	occupied := filepath.Join(nativeRoot, filepath.FromSlash(xOrigin[1:]))
	if err := os.MkdirAll(filepath.Dir(occupied), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(occupied, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeMountAcknowledgement(store, "x", 1, yOrigin); err != nil {
		t.Fatal(err)
	}
	plan := planRouteBackfill(home, mount, store, nativeRoot, mountfs.ManagedNamespaceSnapshot{Routes: map[string]string{}},
		[]vfs.SessionState{{SessionID: "x", Generation: 1}}, routeBackfillExtras{Issues: []vfs.SessionStateIssue{{SessionID: "y"}}})
	for _, decision := range plan.Decisions {
		if decision.SessionID == "x" && decision.Route != "" {
			t.Fatalf("x took %s while y (unreadable) still owns it", decision.Route)
		}
	}
}

func TestFoldedNativeZstCountBlocksRestoreReadiness(t *testing.T) {
	nativeRoot := t.TempDir()
	path := filepath.Join(nativeRoot, "archived_sessions", "rollout-x.jsonl.zst")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("zstd bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An ordinary (restored or never folded) .zst carries no marker.
	if got := foldedNativeZstCount(context.Background(), t.TempDir(), nativeRoot); got != 0 {
		t.Fatalf("unfolded .zst counted: %d", got)
	}
	if err := setXattrForTest(path, nativezst.MarkerAttribute, []byte("{}")); err != nil {
		t.Skipf("extended attributes unavailable here: %v", err)
	}
	if got := foldedNativeZstCount(context.Background(), t.TempDir(), nativeRoot); got != 1 {
		t.Fatalf("folded .zst count = %d, want 1", got)
	}
	// Renamed through the mount, it keeps its marker and still counts.
	renamed := filepath.Join(nativeRoot, "archived_sessions", "backup.zst")
	if err := os.Rename(path, renamed); err != nil {
		t.Fatal(err)
	}
	if got := foldedNativeZstCount(context.Background(), t.TempDir(), nativeRoot); got != 1 {
		t.Fatalf("renamed folded file count = %d, want 1", got)
	}
}

// restore-all must not act while a Codex .zst fold pass holds the gate: the
// pass may have checked the restore marker just before it was written.
func TestRestoreAllWaitsForARunningFoldPass(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Codex .zst folding, and so its gate, exists only on darwin and linux")
	}
	home := t.TempDir()
	store, nativeRoot := filepath.Join(home, "fold-store"), filepath.Join(home, "fold-native")
	if err := os.MkdirAll(filepath.Join(store, "fs"), 0o700); err != nil {
		t.Fatal(err)
	}
	filesystem := mountfs.NewCanonical()
	filesystem.SetNativeRoot(nativeRoot)
	if err := filesystem.SetManagedStore(store); err != nil {
		t.Fatal(err)
	}
	if err := filesystem.PublishRouteBackfill(nil, nil, true); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	previous := runEnrollmentCommand
	runEnrollmentCommand = func(context.Context, []string) error { calls.Add(1); return nil }
	t.Cleanup(func() { runEnrollmentCommand = previous })

	gate, ok, err := nativezst.TryGate(store)
	if err != nil || !ok {
		t.Fatalf("take gate = %t, %v", ok, err)
	}
	done := make(chan error, 1)
	var result FSRestoreAllResult
	go func() {
		var err error
		result, err = restoreAll(context.Background(), home, store, filepath.Join(home, "fold-fs"), nativeRoot, true)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("restore-all finished while a fold pass held the gate: %v", err)
	case <-time.After(400 * time.Millisecond):
	}
	if !restoreAllInProgress(store) {
		t.Fatal("restore marker was not written before waiting")
	}
	if calls.Load() != 0 {
		t.Fatal("restore-all ran a restore step while the gate was held")
	}
	_ = gate.Close()
	select {
	case err := <-done:
		if err != nil || !result.Ready {
			t.Fatalf("restore-all = %+v, %v", result, err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("restore-all did not continue after the gate was released")
	}
	// The pass that runs next sees the marker and leaves everything alone.
	if next, ok, err := nativezst.TryGate(store); err != nil || !ok {
		t.Fatalf("gate after restore-all = %t, %v", ok, err)
	} else {
		_ = next.Close()
	}
}
