package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/samekind/codexfold/internal/codex"
	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/mountfs"
	"github.com/samekind/codexfold/internal/vfs"
)

// Routes of managed files come from CodexFold's own records, never from
// Codex's thread index. Codex repoints threads.rollout_path for its own reasons
// (continuation rollouts on compaction, edit, revert and fork; .zst
// compression; archive), and following it moved folded sessions onto files
// Codex had just created. The namespace (fs/namespace.json) is the authority;
// a legacy session folded before the namespace named every file falls back to
// the path recorded in its manifest until the one-time backfill names it.

// manifestRolloutPath reads only the session block at the head of a manifest.
// Manifests can be megabytes; the session block comes first.
func manifestRolloutPath(store, sessionID string) (string, error) {
	file, err := os.Open(fold.ManifestPath(store, sessionID))
	if err != nil {
		return "", err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return "", errors.New("manifest is not a JSON object")
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return "", err
		}
		key, _ := token.(string)
		if key != "session" {
			var skip json.RawMessage
			if err := decoder.Decode(&skip); err != nil {
				return "", err
			}
			continue
		}
		var session fold.ManifestSession
		if err := decoder.Decode(&session); err != nil {
			return "", err
		}
		if session.ID != sessionID {
			return "", fmt.Errorf("manifest belongs to %q", session.ID)
		}
		return session.RolloutPath, nil
	}
	return "", io.ErrUnexpectedEOF
}

// manifestRoute maps the path a legacy session was folded from to its route.
func manifestRoute(home, mount, store, sessionID string) (string, bool) {
	path, err := manifestRolloutPath(store, sessionID)
	if err != nil || path == "" {
		return "", false
	}
	route, err := canonicalNamespaceRoute(home, mount, path)
	if err != nil || !safeManagedRoute(route) {
		route = routeFromRolloutPath(path)
	}
	if !safeManagedRoute(route) {
		return "", false
	}
	return route, true
}

// routeFromRolloutPath finds the route in a rollout path recorded under any
// Codex home, mount alias or native root: everything from the last
// "/sessions/" or "/archived_sessions/" component on. It does not depend on
// where this daemon's mount happens to be.
func routeFromRolloutPath(rolloutPath string) string {
	slashed := filepath.ToSlash(filepath.Clean(rolloutPath))
	// Only an unambiguous path is mapped: with several such components the
	// split point is a guess, and a wrong route is worse than none (the
	// session is then left unresolved for an operator).
	found, at := 0, -1
	for _, marker := range []string{"/sessions/", "/archived_sessions/"} {
		for offset := 0; ; {
			index := strings.Index(slashed[offset:], marker)
			if index < 0 {
				break
			}
			found++
			at = offset + index
			offset += index + 1
		}
	}
	if found != 1 {
		return ""
	}
	return slashed[at:]
}

// legacyRoute is the route a legacy session (not yet named) had before the
// upgrade: the last route the daemon acknowledged, which is what Codex saw and
// what requests created before the upgrade compare with; else the path it
// was folded from.
func legacyRoute(home, mount, store, sessionID string) (string, bool) {
	if ack, ok := readMountAcknowledgement(store, sessionID); ok && safeManagedRoute(ack.Route) {
		return ack.Route, true
	}
	return manifestRoute(home, mount, store, sessionID)
}

// managedObjectGone answers ForgetNamesWithoutState with positive evidence
// only: a retired state, a completed purge, or for a hidden entry nothing left
// at all. A session directory or a registry entry means it is still there.
func managedObjectGone(store, id string, hidden, registered bool) bool {
	if registered || !validSessionID(id) {
		return false
	}
	if _, err := os.Lstat(filepath.Join(store, "fs", "sessions", id)); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	purged := false
	if _, err := os.Lstat(filepath.Join(store, "fs", "deletion-purges", id+".json")); err == nil {
		purged = true
	}
	if purged {
		return true
	}
	if _, err := vfs.LoadSessionDeletion(store, id); !errors.Is(err, os.ErrNotExist) {
		// Deletion still in progress (or unreadable): keep the entry.
		return false
	}
	if entries, err := os.ReadDir(filepath.Join(store, "fs", "retired")); err == nil {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), id+"-") {
				return true
			}
		}
	}
	// A hidden entry with no state, no deletion and no retirement is an
	// aborted fold that never had an object.
	return hidden
}

func homeRolloutPath(home, route string) string {
	return filepath.Join(home, filepath.FromSlash(strings.TrimPrefix(route, "/")))
}

// managedRouteSessions describes managed sessions in the shape the recovery and
// retirement code consumes, built only from CodexFold's records: named routes
// from the namespace, and, until the backfill completes, manifest routes for
// legacy states with no entry. Hidden and unresolved sessions are omitted.
func managedRouteSessions(home, mount, store string, states []vfs.SessionState) ([]codex.Session, error) {
	snapshot, err := mountfs.ManagedNamespaceSnapshotFromStore(store)
	if err != nil {
		return nil, err
	}
	return managedRouteSessionsFromSnapshot(home, mount, store, snapshot, states), nil
}

func managedRouteSessionsFromSnapshot(home, mount, store string, snapshot mountfs.ManagedNamespaceSnapshot, states []vfs.SessionState) []codex.Session {
	return managedRouteSessionsWith(home, mount, store, snapshot, states, legacyRoute)
}

// migrationRouteSessions locates legacy sessions where interrupted-migration
// recovery and the backfill both look: the path each was folded from.
func migrationRouteSessions(home, mount, store string, states []vfs.SessionState) ([]codex.Session, error) {
	snapshot, err := mountfs.ManagedNamespaceSnapshotFromStore(store)
	if err != nil {
		return nil, err
	}
	return managedRouteSessionsWith(home, mount, store, snapshot, states, manifestRoute), nil
}

func managedRouteSessionsWith(home, mount, store string, snapshot mountfs.ManagedNamespaceSnapshot, states []vfs.SessionState, legacy func(home, mount, store, id string) (string, bool)) []codex.Session {
	sessions := make([]codex.Session, 0, len(snapshot.Routes)+len(states))
	for id, route := range snapshot.Routes {
		if route != "" {
			sessions = append(sessions, codex.Session{ID: id, RolloutPath: homeRolloutPath(home, route)})
		}
	}
	if !snapshot.Complete {
		for _, state := range states {
			id := state.SessionID
			if _, named := snapshot.Routes[id]; named {
				continue
			}
			if _, unresolved := snapshot.Unresolved[id]; unresolved {
				continue
			}
			if route, ok := legacy(home, mount, store, id); ok {
				sessions = append(sessions, codex.Session{ID: id, RolloutPath: homeRolloutPath(home, route)})
			}
		}
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].ID < sessions[j].ID })
	return sessions
}

// managedRouteSessionsWithIssues also covers states that failed to load, so
// state-issue recovery still recognises a legacy session by its manifest.
func managedRouteSessionsWithIssues(home, mount, store string, states []vfs.SessionState, issues []vfs.SessionStateIssue) ([]codex.Session, error) {
	all := append([]vfs.SessionState(nil), states...)
	for _, issue := range issues {
		if validSessionID(issue.SessionID) {
			all = append(all, vfs.SessionState{SessionID: issue.SessionID})
		}
	}
	sessions, err := managedRouteSessions(home, mount, store, all)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(sessions))
	unique := sessions[:0]
	for _, session := range sessions {
		if _, duplicate := seen[session.ID]; duplicate {
			continue
		}
		seen[session.ID] = struct{}{}
		unique = append(unique, session)
	}
	return unique, nil
}

// managedRouteLoader is the drop-in replacement for codex.LoadSessions in code
// that only needs each managed session's route.
func managedRouteLoader(mount, store string) func(string) ([]codex.Session, error) {
	return func(home string) ([]codex.Session, error) {
		states, _, err := vfs.DiscoverSessionStatesDetailedReadOnly(store)
		if err != nil {
			return nil, err
		}
		return managedRouteSessions(home, mount, store, states)
	}
}

// managedRouteOf returns the route a managed session currently has according
// to CodexFold's records, for fences that used to re-read Codex.
func managedRouteOf(home, mount, store, sessionID string) (string, error) {
	return managedRouteOfWith(home, mount, store, sessionID, legacyRoute)
}

// migrationRouteOf is managedRouteOf for interrupted-migration recovery: a
// legacy session's route is the path it was folded from.
func migrationRouteOf(home, mount, store, sessionID string) (string, error) {
	return managedRouteOfWith(home, mount, store, sessionID, manifestRoute)
}

func managedRouteOfWith(home, mount, store, sessionID string, legacy func(home, mount, store, id string) (string, bool)) (string, error) {
	snapshot, err := mountfs.ManagedNamespaceSnapshotFromStore(store)
	if err != nil {
		return "", err
	}
	if route, named := snapshot.Routes[sessionID]; named {
		if route == "" {
			return "", codex.ErrSessionNotFound
		}
		return route, nil
	}
	if _, unresolved := snapshot.Unresolved[sessionID]; unresolved || snapshot.Complete {
		return "", codex.ErrSessionNotFound
	}
	if route, ok := legacy(home, mount, store, sessionID); ok {
		return route, nil
	}
	return "", codex.ErrSessionNotFound
}

// routeBackfillDecision is one row of the one-time legacy backfill.
type routeBackfillDecision struct {
	SessionID  string   `json:"session_id"`
	Route      string   `json:"route,omitempty"`
	Unresolved bool     `json:"unresolved,omitempty"`
	Deferred   bool     `json:"deferred,omitempty"`
	Reason     string   `json:"reason"`
	Candidates []string `json:"candidates,omitempty"`
}

type routeBackfillPlan struct {
	Decisions []routeBackfillDecision `json:"decisions"`
	Complete  bool                    `json:"complete"`
}

// planRouteBackfill decides a route for every live state with no namespace
// entry. A route is used only when it is free: no native file at it and no
// other entry claiming it. The manifest route (where the file was folded from)
// is preferred; the last acknowledged mount route is the fallback. Anything
// else is unresolved: not mounted and never treated as deleted. States still
// in an interrupted migration or a pending retirement are deferred so the
// recovery that owns them can finish first.
// routeBackfillExtras carries what the plan needs besides readable states:
// states that failed to load, and ids the durable registry still lists.
type routeBackfillExtras struct {
	Issues     []vfs.SessionStateIssue
	Registered []string
}

func planRouteBackfill(home, mount, store, nativeRoot string, snapshot mountfs.ManagedNamespaceSnapshot, states []vfs.SessionState, extras ...routeBackfillExtras) routeBackfillPlan {
	var issues []vfs.SessionStateIssue
	var registered []string
	for _, extra := range extras {
		issues = append(issues, extra.Issues...)
		registered = append(registered, extra.Registered...)
	}
	claimed := make(map[string]string, len(snapshot.Routes))
	for id, route := range snapshot.Routes {
		if route != "" {
			claimed[route] = id
		}
	}
	nativePath := func(route string) string {
		return filepath.Join(nativeRoot, filepath.FromSlash(strings.TrimPrefix(route, "/")))
	}
	// nativeState is "absent", "present" or "unknown"; anything but a clear
	// "does not exist" or a successful stat is unknown, and an unknown path is
	// decided on a later pass rather than recorded as a conflict.
	nativeState := func(route string) string {
		_, err := os.Lstat(nativePath(route))
		switch {
		case err == nil:
			return "present"
		case errors.Is(err, os.ErrNotExist):
			return "absent"
		default:
			return "unknown"
		}
	}
	nativeExists := func(route string) bool { return nativeState(route) != "absent" }
	free := func(route string) bool {
		if route == "" {
			return false
		}
		if _, taken := claimed[route]; taken {
			return false
		}
		return !nativeExists(route)
	}
	plan := routeBackfillPlan{Complete: true}
	// Two unnamed sessions folded from the same path: neither may take it.
	manifestRoutes := make(map[string]string, len(states))
	claimants := make(map[string]int)
	ackClaimants := make(map[string]int)
	// Count every claim the store knows about, including sessions whose state
	// cannot be read right now, ones only the registry lists, and the
	// candidates of unresolved sessions, so no path is handed to one session
	// while another may still be its owner.
	unnamed := make(map[string]struct{}, len(states)+len(issues)+len(registered))
	for _, state := range states {
		unnamed[state.SessionID] = struct{}{}
	}
	for _, issue := range issues {
		unnamed[issue.SessionID] = struct{}{}
	}
	for _, id := range registered {
		unnamed[id] = struct{}{}
	}
	for id := range unnamed {
		if _, named := snapshot.Routes[id]; named {
			continue
		}
		if _, unresolved := snapshot.Unresolved[id]; unresolved {
			continue
		}
		if route, ok := manifestRoute(home, mount, store, id); ok {
			manifestRoutes[id] = route
			claimants[route]++
		}
		if ack, ok := readMountAcknowledgement(store, id); ok && safeManagedRoute(ack.Route) {
			ackClaimants[ack.Route]++
		}
	}
	for _, conflict := range snapshot.Unresolved {
		for _, candidate := range conflict.Candidates {
			claimants[candidate]++
		}
	}
	seen := make(map[string]struct{}, len(states)+len(issues))
	for _, state := range states {
		seen[state.SessionID] = struct{}{}
	}
	for _, issue := range issues {
		seen[issue.SessionID] = struct{}{}
	}
	for _, id := range registered {
		if _, present := seen[id]; present {
			continue
		}
		if _, named := snapshot.Routes[id]; named {
			continue
		}
		if _, unresolved := snapshot.Unresolved[id]; unresolved {
			continue
		}
		// The registry lists it but its state is missing right now; decide
		// it once the state is back instead of marking the store complete.
		plan.Decisions = append(plan.Decisions, routeBackfillDecision{SessionID: id, Deferred: true, Reason: "registered managed state is missing"})
		plan.Complete = false
	}
	for _, issue := range issues {
		if _, named := snapshot.Routes[issue.SessionID]; named {
			continue
		}
		if _, unresolved := snapshot.Unresolved[issue.SessionID]; unresolved {
			continue
		}
		// A state that cannot be read yet is decided once it can.
		plan.Decisions = append(plan.Decisions, routeBackfillDecision{SessionID: issue.SessionID, Deferred: true, Reason: "managed state could not be read"})
		plan.Complete = false
	}
	for _, state := range states {
		id := state.SessionID
		if _, named := snapshot.Routes[id]; named {
			continue
		}
		if _, unresolved := snapshot.Unresolved[id]; unresolved {
			continue
		}
		if _, pending, err := readRetirementRequest(store, id); err != nil || pending {
			plan.Decisions = append(plan.Decisions, routeBackfillDecision{SessionID: id, Deferred: true, Reason: "retirement request pending"})
			plan.Complete = false
			continue
		}
		manifestCandidate := manifestRoutes[id]
		ackCandidate := ""
		if ack, ok := readMountAcknowledgement(store, id); ok && ack.Generation <= state.Generation && safeManagedRoute(ack.Route) {
			ackCandidate = ack.Route
		}
		if manifestCandidate != "" && nativeState(manifestCandidate) == "unknown" || ackCandidate != "" && nativeState(ackCandidate) == "unknown" {
			plan.Decisions = append(plan.Decisions, routeBackfillDecision{SessionID: id, Deferred: true, Reason: "a candidate path cannot be inspected right now"})
			plan.Complete = false
			continue
		}
		if manifestCandidate != "" && claimants[manifestCandidate] > 1 {
			plan.Decisions = append(plan.Decisions, routeBackfillDecision{SessionID: id, Unresolved: true, Reason: "several managed sessions were folded from this path", Candidates: []string{manifestCandidate}})
			continue
		}
		retained := filepath.Join(store, "fs", "snapshots", id, "native.jsonl")
		// The migration deletes its native source only after the mount
		// acknowledged the route; a retained snapshot with the source still in
		// place is an interrupted migration whatever the acknowledgement says.
		// It is only that migration's source if it still holds the snapshot's
		// bytes; any other file there is a different file and the session is
		// unresolved rather than deferred forever.
		// Like the recovery itself, only an untouched state (no backing, empty
		// delta) can be an interrupted migration.
		interrupted := filepath.Clean(state.NativeSnapshot.Path) == filepath.Clean(retained) &&
			state.BackingPath == "" && emptyDelta(state.DeltaPath) &&
			manifestCandidate != "" && nativeFileMatches(nativePath(manifestCandidate), state.NativeSnapshot)
		switch {
		case interrupted:
			plan.Decisions = append(plan.Decisions, routeBackfillDecision{SessionID: id, Deferred: true, Reason: "interrupted migration not yet recovered", Candidates: []string{manifestCandidate}})
			plan.Complete = false
		case free(manifestCandidate):
			claimed[manifestCandidate] = id
			plan.Decisions = append(plan.Decisions, routeBackfillDecision{SessionID: id, Route: manifestCandidate, Reason: "folded-from path is free"})
		case ackCandidate != manifestCandidate && free(ackCandidate) && claimants[ackCandidate] == 0 && ackClaimants[ackCandidate] == 1:
			// Never take another unnamed session's folded-from path, nor a
			// path two acknowledgements point at.
			claimed[ackCandidate] = id
			plan.Decisions = append(plan.Decisions, routeBackfillDecision{SessionID: id, Route: ackCandidate, Reason: "last mounted path is free"})
		default:
			reason := "no free route"
			if manifestCandidate == "" && ackCandidate == "" {
				reason = "no recorded route"
			} else if manifestCandidate != "" && nativeExists(manifestCandidate) {
				reason = "a native file occupies the folded-from path"
			} else if ackCandidate != "" && nativeExists(ackCandidate) {
				reason = "a native file occupies the last mounted path"
			}
			candidates := make([]string, 0, 2)
			for _, candidate := range []string{manifestCandidate, ackCandidate} {
				if candidate != "" && !slicesContains(candidates, candidate) {
					candidates = append(candidates, candidate)
				}
			}
			plan.Decisions = append(plan.Decisions, routeBackfillDecision{SessionID: id, Unresolved: true, Reason: reason, Candidates: candidates})
		}
	}
	return plan
}

func slicesContains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

// applyRouteBackfill publishes a plan through the daemon's namespace.
func applyRouteBackfill(filesystem *mountfs.Filesystem, plan routeBackfillPlan) error {
	named := make(map[string]string)
	unresolved := make(map[string]mountfs.RouteConflict)
	now := time.Now().UTC().Format(time.RFC3339)
	for _, decision := range plan.Decisions {
		switch {
		case decision.Route != "":
			named[decision.SessionID] = decision.Route
		case decision.Unresolved:
			unresolved[decision.SessionID] = mountfs.RouteConflict{Candidates: decision.Candidates, Reason: decision.Reason, DetectedAt: now}
		}
	}
	return filesystem.PublishRouteBackfill(named, unresolved, plan.Complete)
}

func readMountAcknowledgement(store, sessionID string) (mountAcknowledgement, bool) {
	path := filepath.Join(filepath.Clean(store), "fs", "sessions", sessionID, "mounted.json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return mountAcknowledgement{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return mountAcknowledgement{}, false
	}
	var ack mountAcknowledgement
	if json.Unmarshal(data, &ack) != nil || ack.Route == "" {
		return mountAcknowledgement{}, false
	}
	return ack, true
}

var lastRouteBackfillReport string

// reportRouteBackfill logs a backfill pass once per distinct outcome.
// `fs namespace backfill --dry-run --json` shows the full table.
func reportRouteBackfill(writer io.Writer, plan routeBackfillPlan) {
	named, unresolved, deferred := 0, make([]string, 0), make([]string, 0)
	for _, decision := range plan.Decisions {
		switch {
		case decision.Route != "":
			named++
		case decision.Unresolved:
			unresolved = append(unresolved, decision.SessionID+" ("+decision.Reason+")")
		case decision.Deferred:
			deferred = append(deferred, decision.SessionID+" ("+decision.Reason+")")
		}
	}
	summary := fmt.Sprintf("route backfill: named=%d unresolved=%d deferred=%d complete=%t", named, len(unresolved), len(deferred), plan.Complete)
	if len(unresolved) != 0 {
		summary += "; unresolved: " + strings.Join(unresolved, ", ")
	}
	if len(deferred) != 0 {
		summary += "; deferred: " + strings.Join(deferred, ", ")
	}
	if summary == lastRouteBackfillReport {
		return
	}
	lastRouteBackfillReport = summary
	if len(plan.Decisions) != 0 {
		_, _ = fmt.Fprintln(writer, summary)
	}
}

// safeManagedRoute accepts only clean .jsonl routes inside the two namespaces.
func safeManagedRoute(route string) bool {
	if route == "" || path.Clean(route) != route || !strings.HasSuffix(route, ".jsonl") {
		return false
	}
	return strings.HasPrefix(route, "/sessions/") || strings.HasPrefix(route, "/archived_sessions/")
}

// nativeFileMatches reports whether path holds exactly expected's bytes.
func nativeFileMatches(path string, expected vfs.NativeFile) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != expected.Bytes {
		return false
	}
	actual, err := hashPath(path)
	return err == nil && actual.SHA256 == expected.SHA256
}

func emptyDelta(path string) bool {
	if path == "" {
		return true
	}
	info, err := os.Stat(path)
	return errors.Is(err, os.ErrNotExist) || err == nil && info.Size() == 0
}
