package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samekind/codexfold/internal/enroll"
	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/mountfs"
	"github.com/samekind/codexfold/internal/pack"
	"github.com/samekind/codexfold/internal/vfs"
)

// nativeEnrollmentFixture is fsFixture with the rollout moved where enrollment
// now looks for it: the native tree, under archived_sessions or sessions. The
// Codex home's session directories point at the native tree the way they point
// at the mount on a real machine, so the planner's Codex-visible paths resolve.
func nativeEnrollmentFixture(t *testing.T, archived bool) (home, store, nativeRoot, nativePath string) {
	t.Helper()
	home, store, original := fsFixture(t, archived)
	nativeRoot = filepath.Join(home, "fold-native")
	for _, top := range []string{"sessions", "archived_sessions"} {
		if err := os.MkdirAll(filepath.Join(nativeRoot, top), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(nativeRoot, top), filepath.Join(home, top)); err != nil {
			t.Fatal(err)
		}
	}
	top := "sessions"
	if archived {
		top = "archived_sessions"
	}
	nativePath = filepath.Join(nativeRoot, top, "rollout-session.jsonl")
	if err := os.Rename(original, nativePath); err != nil {
		t.Fatal(err)
	}
	return home, store, nativeRoot, nativePath
}

// addNativeEnrollmentCandidate places another rollout in the native tree.
func addNativeEnrollmentCandidate(t *testing.T, nativeRoot, name string, content []byte) string {
	t.Helper()
	if content == nil {
		content = []byte("{\"type\":\"session_meta\"}\n{\"value\":\"" + name + "-repeated-field-value\"}\n")
	}
	path := filepath.Join(nativeRoot, "archived_sessions", "rollout-"+name+".jsonl")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// candidateKeys maps native paths to the planner keys a scan gives them.
func candidateKeys(t *testing.T, home, nativeRoot, store string) map[string]string {
	t.Helper()
	_, candidates, err := scanEnrollmentCandidates(home, nativeRoot, store)
	if err != nil {
		t.Fatal(err)
	}
	keys := make(map[string]string, len(candidates))
	for key, candidate := range candidates {
		keys[candidate.Native] = key
	}
	return keys
}

// markCandidatesStable records every scanned candidate as unchanged for an
// hour, so a plan selects it at once.
func markCandidatesStable(t *testing.T, home, nativeRoot, store string) map[string]string {
	t.Helper()
	sessions, candidates, err := scanEnrollmentCandidates(home, nativeRoot, store)
	if err != nil {
		t.Fatal(err)
	}
	observations := make(enroll.Observations, len(sessions))
	keys := make(map[string]string, len(sessions))
	for _, session := range sessions {
		info, err := os.Stat(session.RolloutPath)
		if err != nil {
			t.Fatal(err)
		}
		observations[session.ID] = enroll.Observation{
			Path: filepath.Clean(session.RolloutPath), Size: info.Size(), ModTimeUnixNano: info.ModTime().UnixNano(),
			StableSinceUnixNano: time.Now().Add(-time.Hour).UnixNano(),
		}
		keys[candidates[session.ID].Native] = session.ID
	}
	if err := enroll.SaveObservations(enrollmentObservationPath(store), observations); err != nil {
		t.Fatal(err)
	}
	return keys
}

// fakeEnrollmentDaemon answers enrollment hand-offs without a running daemon.
// decide returns the verdict for each request; nil commits everything.
func fakeEnrollmentDaemon(t *testing.T, decide func(enrollmentRequest) enrollmentResult) *[]enrollmentRequest {
	t.Helper()
	var mu sync.Mutex
	requests := make([]enrollmentRequest, 0)
	previous := enrollNativeCandidate
	enrollNativeCandidate = func(_ context.Context, _ string, request enrollmentRequest) (enrollmentResult, error) {
		mu.Lock()
		requests = append(requests, request)
		mu.Unlock()
		if decide != nil {
			return decide(request), nil
		}
		return enrollmentResult{ID: request.ID, Route: request.Route, Committed: true}, nil
	}
	t.Cleanup(func() { enrollNativeCandidate = previous })
	return &requests
}

func nativeEnrollmentFlags(home, store, nativeRoot string, batch int) enrollmentFlags {
	return enrollmentFlags{
		codexHome: home, storeDir: store, mountPoint: filepath.Join(home, "mount"),
		nativeRoot: nativeRoot, canonicalNamespace: true,
		stableFor: time.Nanosecond, batchSize: batch,
	}
}

// daemonEnrollmentFixture is a real canonical filesystem with an empty store
// and one native rollout, plus an in-process fold child.
func daemonEnrollmentFixture(t *testing.T, content []byte) (*mountfs.Filesystem, string, string, string, string) {
	t.Helper()
	return daemonEnrollmentFixtureWithPack(t, content, true)
}

func daemonEnrollmentFixtureWithPack(t *testing.T, content []byte, seedPack bool) (*mountfs.Filesystem, string, string, string, string) {
	t.Helper()
	home := t.TempDir()
	store := filepath.Join(home, "fold-store")
	nativeRoot := filepath.Join(home, "fold-native")
	route := "/archived_sessions/rollout-daemon.jsonl"
	nativePath := filepath.Join(nativeRoot, filepath.FromSlash(route[1:]))
	if err := os.MkdirAll(filepath.Dir(nativePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(store, "fs"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A store that already has a published pack, as on any machine that has
	// enrolled before. A brand-new store has none; see the fresh-store test.
	if seedPack {
		seedPublishedPackForTest(t, home, store)
	}
	if err := os.WriteFile(nativePath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return finishDaemonEnrollmentFixture(t, home, store, nativeRoot, route, nativePath)
}

func seedPublishedPackForTest(t *testing.T, home, store string) {
	t.Helper()
	seed := filepath.Join(home, "seed.jsonl")
	if err := os.WriteFile(seed, []byte("{\"type\":\"session_meta\"}\n{\"value\":\"seed\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fold.Fold(context.Background(), fold.Session{ID: "seed", RolloutPath: seed}, fold.FoldOptions{StoreDir: store, Apply: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := pack.Build(context.Background(), store, pack.BuildOptions{}); err != nil {
		t.Fatal(err)
	}
}

func finishDaemonEnrollmentFixture(t *testing.T, home, store, nativeRoot, route, nativePath string) (*mountfs.Filesystem, string, string, string, string) {
	t.Helper()
	filesystem := mountfs.NewCanonical()
	filesystem.SetNativeRoot(nativeRoot)
	if err := filesystem.SetManagedStore(store); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = filesystem.CloseSessions() })
	previous := runEnrollmentCommand
	runEnrollmentCommand = func(ctx context.Context, args []string) error {
		if len(args) == 0 || (args[0] != "fold" && args[0] != "pack") {
			t.Fatalf("unexpected enrollment child %v", args)
		}
		root := NewRootCommand()
		root.SetOut(&bytes.Buffer{})
		root.SetErr(&bytes.Buffer{})
		root.SetArgs(args)
		return root.ExecuteContext(ctx)
	}
	t.Cleanup(func() { runEnrollmentCommand = previous })
	return filesystem, home, store, route, nativePath
}

func writeEnrollmentRequestForTest(t *testing.T, store, route, nativePath string) string {
	t.Helper()
	info, err := os.Lstat(nativePath)
	if err != nil {
		t.Fatal(err)
	}
	id, err := newEnrollmentID()
	if err != nil {
		t.Fatal(err)
	}
	request := enrollmentRequest{ID: id, Route: route, Observed: mountfs.NativeFileIdentity(info), CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	if err := writeJSONAtomically(filepath.Join(enrollmentRequestDirectory(store), id+".json"), request); err != nil {
		t.Fatal(err)
	}
	return id
}

func readEnrollmentResultForTest(t *testing.T, store, id string) enrollmentResult {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(enrollmentRequestDirectory(store), id+".result.json"))
	if err != nil {
		t.Fatal(err)
	}
	var result enrollmentResult
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(enrollmentRequestDirectory(store), id+".json")); !os.IsNotExist(err) {
		t.Fatalf("answered request was not removed: %v", err)
	}
	return result
}

func readMountedForTest(t *testing.T, filesystem *mountfs.Filesystem, route string) []byte {
	t.Helper()
	attr, errno := filesystem.Getattr(route)
	if errno != 0 {
		t.Fatalf("getattr %s: %v", route, errno)
	}
	handle, errno := filesystem.Open(route, os.O_RDONLY)
	if errno != 0 {
		t.Fatalf("open %s: %v", route, errno)
	}
	defer filesystem.Release(handle)
	buffer := make([]byte, attr.Size)
	n, errno := filesystem.Read(handle, buffer, 0)
	if errno != 0 {
		t.Fatalf("read %s: %v", route, errno)
	}
	return buffer[:n]
}

func TestEnrollmentDaemonCommitsANativeFileUnderAFileID(t *testing.T) {
	content := []byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"thread\"}}\n{\"type\":\"event_msg\",\"payload\":{\"message\":\"daemon enrollment keeps every byte\"}}\n")
	filesystem, home, store, route, nativePath := daemonEnrollmentFixture(t, content)
	id := writeEnrollmentRequestForTest(t, store, route, nativePath)

	if err := processEnrollmentRequests(context.Background(), filesystem, home, store); err != nil {
		t.Fatal(err)
	}
	result := readEnrollmentResultForTest(t, store, id)
	if !result.Committed || result.Error != "" || !strings.HasPrefix(id, "file-") {
		t.Fatalf("daemon enrollment result = %+v", result)
	}
	snapshot := filesystem.ManagedNamespaceSnapshot()
	if snapshot.Routes[id] != route {
		t.Fatalf("namespace route for %s = %q, want %q (routes %v)", id, snapshot.Routes[id], route, snapshot.Routes)
	}
	if _, err := os.Lstat(nativePath); !os.IsNotExist(err) {
		t.Fatalf("native file was not handed over after publication: %v", err)
	}
	if got := readMountedForTest(t, filesystem, route); !bytes.Equal(got, content) {
		t.Fatalf("mounted bytes = %q, want the original %q", got, content)
	}
}

func TestEnrollmentDaemonRejectsAFileThatChangedAfterItWasObserved(t *testing.T) {
	content := []byte("{\"type\":\"session_meta\"}\n{\"value\":\"observed\"}\n")
	filesystem, home, store, route, nativePath := daemonEnrollmentFixture(t, content)
	id := writeEnrollmentRequestForTest(t, store, route, nativePath)
	changed := append(append([]byte(nil), content...), []byte("{\"value\":\"appended after planning\"}\n")...)
	if err := os.WriteFile(nativePath, changed, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := processEnrollmentRequests(context.Background(), filesystem, home, store); err != nil {
		t.Fatal(err)
	}
	result := readEnrollmentResultForTest(t, store, id)
	if result.Committed || !result.Rejected {
		t.Fatalf("changed file result = %+v", result)
	}
	if data, err := os.ReadFile(nativePath); err != nil || !bytes.Equal(data, changed) {
		t.Fatalf("rejected native file changed: bytes=%d err=%v", len(data), err)
	}
	if _, named := filesystem.ManagedNamespaceSnapshot().Routes[id]; named {
		t.Fatal("a rejected enrollment left a namespace entry")
	}
	if _, err := os.Stat(filepath.Join(store, "fs", "sessions", id)); !os.IsNotExist(err) {
		t.Fatalf("a rejected enrollment left managed state: %v", err)
	}
}

func TestEnrollmentDaemonRejectsAnInvalidRolloutAndLeavesItUntouched(t *testing.T) {
	invalid := []byte{'{', '"', 'x', '"', ':', '"', 0xff, '"', '}', '\n'}
	filesystem, home, store, route, nativePath := daemonEnrollmentFixture(t, invalid)
	runEnrollmentCommand = func(context.Context, []string) error {
		t.Fatal("an invalid rollout reached the fold child")
		return nil
	}
	id := writeEnrollmentRequestForTest(t, store, route, nativePath)

	if err := processEnrollmentRequests(context.Background(), filesystem, home, store); err != nil {
		t.Fatal(err)
	}
	result := readEnrollmentResultForTest(t, store, id)
	if result.Committed || !strings.Contains(result.Error, "not valid UTF-8") {
		t.Fatalf("invalid rollout result = %+v", result)
	}
	if data, err := os.ReadFile(nativePath); err != nil || !bytes.Equal(data, invalid) {
		t.Fatalf("invalid native rollout changed: bytes=%d err=%v", len(data), err)
	}
	if _, named := filesystem.ManagedNamespaceSnapshot().Routes[id]; named {
		t.Fatal("an invalid rollout left a namespace entry")
	}
	states, err := vfs.DiscoverSessionStates(store)
	if err != nil || len(states) != 0 {
		t.Fatalf("invalid enrollment created managed state: states=%#v err=%v", states, err)
	}
}

// A fresh install has never published a pack: the first enrollment must still
// commit, serving the newly folded objects from loose storage.
func TestEnrollmentDaemonCommitsIntoAStoreWithNoPackYet(t *testing.T) {
	content := []byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"first\"}}\n{\"type\":\"event_msg\",\"payload\":{\"message\":\"the very first enrollment\"}}\n")
	filesystem, home, store, route, nativePath := daemonEnrollmentFixtureWithPack(t, content, false)
	if packPublished(store) {
		t.Fatal("fixture unexpectedly has a pack")
	}
	id := writeEnrollmentRequestForTest(t, store, route, nativePath)
	if err := processEnrollmentRequests(context.Background(), filesystem, home, store); err != nil {
		t.Fatal(err)
	}
	if result := readEnrollmentResultForTest(t, store, id); !result.Committed {
		t.Fatalf("first enrollment into an empty store = %+v", result)
	}
	// The daemon publishes the store's first pack before answering, so a
	// restart never finds managed state without one.
	if !packPublished(store) {
		t.Fatal("no pack was published after the first enrollment")
	}
	if got := readMountedForTest(t, filesystem, route); !bytes.Equal(got, content) {
		t.Fatalf("mounted bytes = %q, want %q", got, content)
	}
}

// A daemon that stopped after committing but before answering replays its own
// request. The replay must answer "committed" and leave the published session
// and everything it owns in place.
func TestEnrollmentDaemonReplayOfACommittedRequestKeepsTheSession(t *testing.T) {
	content := []byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"replay\"}}\n{\"type\":\"event_msg\",\"payload\":{\"message\":\"published once\"}}\n")
	filesystem, home, store, route, nativePath := daemonEnrollmentFixture(t, content)
	info, err := os.Lstat(nativePath)
	if err != nil {
		t.Fatal(err)
	}
	id := writeEnrollmentRequestForTest(t, store, route, nativePath)
	request := enrollmentRequest{ID: id, Route: route, Observed: mountfs.NativeFileIdentity(info)}
	if err := processEnrollmentRequests(context.Background(), filesystem, home, store); err != nil {
		t.Fatal(err)
	}
	if result := readEnrollmentResultForTest(t, store, id); !result.Committed {
		t.Fatalf("first answer = %+v", result)
	}
	// The same request file again, as if the daemon crashed before removing it.
	if err := writeJSONAtomically(filepath.Join(enrollmentRequestDirectory(store), id+".json"), request); err != nil {
		t.Fatal(err)
	}
	if err := processEnrollmentRequests(context.Background(), filesystem, home, store); err != nil {
		t.Fatal(err)
	}
	if result := readEnrollmentResultForTest(t, store, id); !result.Committed {
		t.Fatalf("replayed answer = %+v", result)
	}
	for _, path := range []string{
		filepath.Join(store, "fs", "sessions", id, "state.json"),
		filepath.Join(store, "manifests", id+".json"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("replay removed %s: %v", path, err)
		}
	}
	if got := readMountedForTest(t, filesystem, route); !bytes.Equal(got, content) {
		t.Fatalf("mounted bytes after replay = %q", got)
	}
}

type failingObjectReader struct{}

func (failingObjectReader) ReadAt(context.Context, fold.ObjectRef, []byte, int64) (int, error) {
	return 0, errors.New("object retired from loose storage")
}

// A session published before its pack existed keeps reading after its loose
// objects are retired: the reader falls back to the store's current pack.
func TestRefreshingReaderFallsBackToTheCurrentPack(t *testing.T) {
	home := t.TempDir()
	store := filepath.Join(home, "fold-store")
	source := filepath.Join(home, "source.jsonl")
	if err := os.WriteFile(source, []byte("{\"type\":\"session_meta\"}\n{\"value\":\"packed later\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := fold.Fold(context.Background(), fold.Session{ID: "late", RolloutPath: source}, fold.FoldOptions{StoreDir: store, Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pack.Build(context.Background(), store, pack.BuildOptions{}); err != nil {
		t.Fatal(err)
	}
	manifest, err := fold.LoadManifestPath(result.ManifestPath)
	if err != nil || len(manifest.Parts) == 0 {
		t.Fatalf("manifest parts=%d err=%v", len(manifest.Parts), err)
	}
	ref := manifest.Parts[0].Object
	reader := newRefreshingObjectReader(store, failingObjectReader{}, nil)
	defer reader.Close()
	buffer := make([]byte, ref.RawBytes)
	n, err := reader.ReadAt(context.Background(), ref, buffer, 0)
	if err != nil && !errors.Is(err, io.EOF) || int64(n) != ref.RawBytes {
		t.Fatalf("fallback read n=%d err=%v", n, err)
	}
}
