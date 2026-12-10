//go:build darwin

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/samekind/codexfold/internal/mountfs"
	"github.com/samekind/codexfold/internal/vfs"
)

// TestFileIdentityOnARealFSKitMount drives the per-file model through the
// installed FSKit extension on an isolated resource and mount point, with the
// file operations Codex performs: fold, append, a continuation rollout created
// next to the folded one, archive (rename), a daemon restart, and unlink. It
// never touches ~/.codex. Run with CODEXFOLD_NAMESPACE_LIVE=1.
func TestFileIdentityOnARealFSKitMount(t *testing.T) {
	if os.Getenv("CODEXFOLD_NAMESPACE_LIVE") != "1" {
		t.Skip("explicit isolated native FSKit run required (CODEXFOLD_NAMESPACE_LIVE=1)")
	}
	original := []byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"thread\"}}\n{\"type\":\"event_msg\",\"payload\":{\"message\":\"history before the fold\"}}\n")
	filesystem, home, store, route, nativePath := daemonEnrollmentFixtureWithPack(t, original, false)
	nativeRoot := filepath.Join(home, "fold-native")
	// Codex's two namespace directories always exist in a real native root.
	for _, top := range []string{"sessions", "archived_sessions"} {
		if err := os.MkdirAll(filepath.Join(nativeRoot, top), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mount := mountIsolatedFSKit(t, filesystem)
	visible := func(route string) string { return filepath.Join(mount, filepath.FromSlash(route[1:])) }

	// 1. Fold: the daemon transaction publishes the file under a file- id.
	id := writeEnrollmentRequestForTest(t, store, route, nativePath)
	if err := processEnrollmentRequests(context.Background(), filesystem, home, store); err != nil {
		t.Fatal(err)
	}
	if result := readEnrollmentResultForTest(t, store, id); !result.Committed {
		t.Fatalf("enrollment = %+v", result)
	}
	if got, err := os.ReadFile(visible(route)); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("folded file through the mount: %v %q", err, got)
	}
	if _, err := os.Lstat(nativePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("native file still present after the fold: %v", err)
	}

	// 2. Codex appends to the folded rollout.
	appended := []byte("{\"type\":\"event_msg\",\"payload\":{\"message\":\"appended after the fold\"}}\n")
	file, err := os.OpenFile(visible(route), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(appended); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	want := append(append([]byte(nil), original...), appended...)
	if got, err := os.ReadFile(visible(route)); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("after append: %v %q", err, got)
	}

	// 3. Codex continues the thread in a new rollout next to it (compaction,
	//    edit, revert, fork). It stays an ordinary native file and the folded
	//    original keeps its path.
	continuation := "/sessions/2026/11/26/rollout-2026-11-26T10-00-00-thread_continuation.jsonl"
	if err := os.MkdirAll(filepath.Dir(visible(continuation)), 0o700); err != nil {
		t.Fatal(err)
	}
	continued := []byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"thread\",\"ordinal\":2}}\n")
	if err := os.WriteFile(visible(continuation), continued, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(nativeRoot, filepath.FromSlash(continuation[1:]))); err != nil || !bytes.Equal(got, continued) {
		t.Fatalf("continuation is not an ordinary native file: %v %q", err, got)
	}
	if got, err := os.ReadFile(visible(route)); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("folded original changed when a continuation appeared: %v", err)
	}
	if snapshot := filesystem.ManagedNamespaceSnapshot(); snapshot.Routes[id] != route {
		t.Fatalf("folded original moved: %v", snapshot.Routes)
	}

	// 4. Archive: rename through the mount; the namespace follows the rename.
	archived := "/archived_sessions/" + filepath.Base(route)
	if err := os.MkdirAll(filepath.Dir(visible(archived)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(visible(route), visible(archived)); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(visible(archived)); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("archived file: %v", err)
	}
	if snapshot := filesystem.ManagedNamespaceSnapshot(); snapshot.Routes[id] != archived {
		t.Fatalf("archive rename not recorded: %v", snapshot.Routes)
	}

	// 5. A restarted daemon reads its routes from the namespace alone.
	restarted := mountfs.NewCanonical()
	restarted.SetNativeRoot(nativeRoot)
	if err := restarted.SetManagedStore(store); err != nil {
		t.Fatal(err)
	}
	if snapshot := restarted.ManagedNamespaceSnapshot(); snapshot.Routes[id] != archived {
		t.Fatalf("restarted namespace routes = %v", snapshot.Routes)
	}

	// 6. Unlink the continuation (native) and the folded file (managed).
	if err := os.Remove(visible(continuation)); err != nil {
		t.Fatal(err)
	}
	filesystem.SetSessionDeletionPublisher(func(state vfs.SessionState, route string) error {
		_, err := vfs.PublishSessionDeletion(store, state, route)
		return err
	})
	if err := os.Remove(visible(archived)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(visible(archived)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unlinked managed file still visible: %v", err)
	}
	n, err := mountfs.ManagedNamespaceSnapshotFromStore(store)
	if err != nil {
		t.Fatal(err)
	}
	if route, named := n.Routes[id]; !named || route != "" {
		t.Fatalf("unlinked managed file entry = %q (named %t)", route, named)
	}
	if deletion, err := vfs.LoadSessionDeletion(store, id); err != nil || deletion.Route != archived {
		t.Fatalf("deletion authority = %+v, %v; want route %s", deletion, err, archived)
	}
}

// mountIsolatedFSKit serves filesystem through the installed FSKit extension
// on a fresh resource directory and mount point, unmounting at cleanup.
func mountIsolatedFSKit(t *testing.T, filesystem *mountfs.Filesystem) string {
	t.Helper()
	user, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	resource, err := os.MkdirTemp(filepath.Join(user, "Library", "Group Containers", "group.vip.jstar.codexfold"), "r-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(resource) })
	mount, err := os.MkdirTemp("/private/tmp", "cfd-identity-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(mount) })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- mountfs.ServeNativeFSKit(ctx, filesystem, mountfs.NativeFSKitServerOptions{ResourcePath: resource, SocketPath: filepath.Join(resource, "daemon.sock"), MountPoint: mount})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(resource, "daemon.sock")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("isolated server did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	mountCtx, mountCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer mountCancel()
	if output, err := exec.CommandContext(mountCtx, "/sbin/mount", "-F", "-t", "codexfoldnative", resource, mount).CombinedOutput(); err != nil {
		cancel()
		t.Fatalf("isolated mount: %v %s", err, output)
	}
	t.Cleanup(func() {
		unmountCtx, unmountCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer unmountCancel()
		if output, err := exec.CommandContext(unmountCtx, "/sbin/umount", mount).CombinedOutput(); err != nil {
			t.Errorf("isolated unmount: %v %s", err, output)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("isolated server shutdown timeout")
		}
	})
	return mount
}

// TestRealCodexReadsAFoldedRolloutThroughFSKit has the real Codex app-server
// list a thread's turns from an isolated FSKit mount, first while the rollout
// is an ordinary native file and then after it is folded, and requires the
// same answer. Inputs are copies: CODEXFOLD_CODEX_BINARY (codex executable),
// CODEXFOLD_CODEX_STATE (a copy of state_5.sqlite), CODEXFOLD_CODEX_THREAD (a
// legacy-history thread id) and CODEXFOLD_CODEX_ROLLOUT (a copy of its
// rollout). Nothing under ~/.codex is read or written.
func TestRealCodexReadsAFoldedRolloutThroughFSKit(t *testing.T) {
	binary, stateCopy := os.Getenv("CODEXFOLD_CODEX_BINARY"), os.Getenv("CODEXFOLD_CODEX_STATE")
	threadID, rolloutCopy := os.Getenv("CODEXFOLD_CODEX_THREAD"), os.Getenv("CODEXFOLD_CODEX_ROLLOUT")
	if os.Getenv("CODEXFOLD_NAMESPACE_LIVE") != "1" || binary == "" || stateCopy == "" || threadID == "" || rolloutCopy == "" {
		t.Skip("set CODEXFOLD_NAMESPACE_LIVE=1 and CODEXFOLD_CODEX_{BINARY,STATE,THREAD,ROLLOUT}")
	}
	content, err := os.ReadFile(rolloutCopy)
	if err != nil {
		t.Fatal(err)
	}
	filesystem, home, store, _, _ := daemonEnrollmentFixtureWithPack(t, []byte("{}\n"), false)
	nativeRoot := filepath.Join(home, "fold-native")
	route := "/sessions/2026/11/26/" + filepath.Base(rolloutCopy)
	nativePath := filepath.Join(nativeRoot, filepath.FromSlash(route[1:]))
	if err := os.MkdirAll(filepath.Dir(nativePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nativePath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, top := range []string{"sessions", "archived_sessions"} {
		if err := os.MkdirAll(filepath.Join(nativeRoot, top), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mount := mountIsolatedFSKit(t, filesystem)

	codexHome := filepath.Join(home, "codex-home")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mount, "sessions"), filepath.Join(codexHome, "sessions")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mount, "archived_sessions"), filepath.Join(codexHome, "archived_sessions")); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("/usr/bin/sqlite3", stateCopy, ".backup '"+filepath.Join(codexHome, "state_5.sqlite")+"'").CombinedOutput(); err != nil {
		t.Fatalf("copy state database: %v %s", err, output)
	}
	update := "update threads set rollout_path='" + filepath.Join(codexHome, filepath.FromSlash(route[1:])) + "' where id='" + threadID + "';"
	if output, err := exec.Command("/usr/bin/sqlite3", filepath.Join(codexHome, "state_5.sqlite"), update).CombinedOutput(); err != nil {
		t.Fatalf("point the thread at the isolated mount: %v %s", err, output)
	}

	before, beforeJSON := listCodexTurns(t, binary, codexHome, threadID)
	if before == 0 {
		t.Fatal("Codex listed no turns for the native rollout; pick a thread with history")
	}
	id := writeEnrollmentRequestForTest(t, store, route, nativePath)
	if err := processEnrollmentRequests(context.Background(), filesystem, home, store); err != nil {
		t.Fatal(err)
	}
	if result := readEnrollmentResultForTest(t, store, id); !result.Committed {
		t.Fatalf("enrollment = %+v", result)
	}
	if _, err := os.Lstat(nativePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollout was not folded: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(codexHome, filepath.FromSlash(route[1:]))); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("folded rollout read through Codex's sessions path differs: %v", err)
	}
	after, afterJSON := listCodexTurns(t, binary, codexHome, threadID)
	t.Logf("Codex turns: native=%d folded=%d (%d bytes of rollout, %d bytes of turns)", before, after, len(content), len(beforeJSON))
	if after != before || !bytes.Equal(afterJSON, beforeJSON) {
		t.Fatalf("Codex sees different turns after folding: %d vs %d", after, before)
	}
}

// listCodexTurns pages thread/turns/list from an isolated app-server and
// returns the turn count and the turns as Codex returned them.
func listCodexTurns(t *testing.T, binary, codexHome, threadID string) (int, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "app-server")
	cmd.Env = []string{"CODEX_HOME=" + codexHome, "HOME=" + filepath.Dir(codexHome), "PATH=/usr/bin:/bin"}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	decoder := json.NewDecoder(stdout)
	nextID := 0
	call := func(method string, params any) map[string]any {
		nextID++
		request, _ := json.Marshal(map[string]any{"id": nextID, "method": method, "params": params})
		if _, err := stdin.Write(append(request, '\n')); err != nil {
			t.Fatal(err)
		}
		for {
			var message map[string]any
			if err := decoder.Decode(&message); err != nil {
				t.Fatalf("%s: %v", method, err)
			}
			if id, ok := message["id"].(float64); ok && int(id) == nextID {
				if failure, failed := message["error"]; failed {
					t.Fatalf("%s failed: %v", method, failure)
				}
				result, _ := message["result"].(map[string]any)
				return result
			}
		}
	}
	call("initialize", map[string]any{"clientInfo": map[string]any{"name": "codexfold-live-test", "version": "0"}})
	if _, err := stdin.Write([]byte("{\"method\":\"initialized\"}\n")); err != nil {
		t.Fatal(err)
	}
	var turns []any
	var cursor any
	for page := 0; page < 50; page++ {
		result := call("thread/turns/list", map[string]any{"threadId": threadID, "cursor": cursor, "limit": 100, "itemsView": os.Getenv("CODEXFOLD_CODEX_ITEMS"), "sortDirection": "desc"})
		data, _ := result["data"].([]any)
		turns = append(turns, data...)
		next, ok := result["nextCursor"]
		if !ok || next == nil {
			break
		}
		cursor = next
	}
	encoded, err := json.Marshal(turns)
	if err != nil {
		t.Fatal(err)
	}
	return len(turns), encoded
}
