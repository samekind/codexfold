package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/samekind/codexfold/internal/codex"
	"github.com/samekind/codexfold/internal/mountfs"
	"github.com/samekind/codexfold/internal/nativezst"
	"github.com/samekind/codexfold/internal/vfs"
	"github.com/spf13/cobra"
)

// The restore marker pauses enrollment while everything is turned back into
// ordinary files, and keeps it paused afterwards until the namespace is
// deactivated or the restore is cancelled; otherwise the next enrollment cycle
// would fold the restored files again.
func restoreMarkerPath(store string) string {
	return filepath.Join(filepath.Clean(store), "fs", "restore-all.json")
}

func restoreAllInProgress(store string) bool {
	_, err := os.Lstat(restoreMarkerPath(store))
	return err == nil
}

type FSRestoreAllResult struct {
	DryRun      bool     `json:"dry_run"`
	Named       []string `json:"named"`
	Restored    []string `json:"restored,omitempty"`
	Failed      []string `json:"failed,omitempty"`
	Hidden      int      `json:"hidden_pending_deletion"`
	Unresolved  []string `json:"unresolved,omitempty"`
	ManagedLeft int      `json:"managed_states_left"`
	Ready       bool     `json:"ready_to_deactivate"`
}

func newFSRestoreAllCommand() *cobra.Command {
	var codexHome, storeDir, mountPoint, nativeRoot string
	var apply, cancel, jsonOutput bool
	command := &cobra.Command{
		Use:   "restore-all",
		Short: "Turn every folded file back into an ordinary file, as the first step of an uninstall",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			home, err := codex.ResolveHome(codexHome)
			if err != nil {
				return err
			}
			store := resolveFoldStore(home, storeDir)
			mount := defaultMountPoint(home, mountPoint)
			if nativeRoot == "" {
				nativeRoot = filepath.Join(home, "fold-native")
			}
			if cancel {
				if err := os.Remove(restoreMarkerPath(store)); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				_, err := fmt.Fprintln(command.OutOrStdout(), "restore cancelled; enrollment may fold files again")
				return err
			}
			result, err := restoreAll(command.Context(), home, store, mount, nativeRoot, apply)
			if jsonOutput {
				if writeErr := writeJSON(command, result); writeErr != nil {
					return errors.Join(err, writeErr)
				}
				return err
			}
			_, printErr := fmt.Fprintf(command.OutOrStdout(), "dry_run=%t named=%d restored=%d failed=%d hidden=%d unresolved=%d managed_left=%d ready_to_deactivate=%t\n",
				result.DryRun, len(result.Named), len(result.Restored), len(result.Failed), result.Hidden, len(result.Unresolved), result.ManagedLeft, result.Ready)
			return errors.Join(err, printErr)
		},
	}
	command.Flags().StringVar(&codexHome, "codex-home", "", "Codex home directory; defaults to CODEX_HOME or ~/.codex")
	command.Flags().StringVar(&storeDir, "store", "", "Fold store directory; defaults to <codex-home>/fold-store")
	command.Flags().StringVar(&mountPoint, "mount", "", "Mounted CodexFold filesystem path; defaults to <codex-home>/fold-fs")
	command.Flags().StringVar(&nativeRoot, "native-root", "", "Native rollout root; defaults to <codex-home>/fold-native")
	command.Flags().BoolVar(&apply, "apply", false, "Restore; omitted means report what would be restored")
	command.Flags().BoolVar(&cancel, "cancel", false, "Remove the restore marker so enrollment resumes")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Emit JSON output")
	return command
}

func restoreAll(ctx context.Context, home, store, mount, nativeRoot string, apply bool) (FSRestoreAllResult, error) {
	result := FSRestoreAllResult{DryRun: !apply}
	snapshot, err := mountfs.ManagedNamespaceSnapshotFromStore(store)
	if err != nil {
		return result, err
	}
	for id, route := range snapshot.Routes {
		if route == "" {
			result.Hidden++
		} else {
			result.Named = append(result.Named, id)
		}
	}
	for id, conflict := range snapshot.Unresolved {
		result.Unresolved = append(result.Unresolved, fmt.Sprintf("%s (%s)", id, conflict.Reason))
	}
	sort.Strings(result.Named)
	sort.Strings(result.Unresolved)
	if len(result.Unresolved) != 0 {
		return result, fmt.Errorf("%d managed session(s) have no resolved route; resolve them first with `fs namespace resolve`", len(result.Unresolved))
	}
	if !snapshot.Complete {
		return result, errors.New("the daemon has not finished naming legacy managed sessions; start `fs serve` and retry")
	}
	if apply {
		if err := writeJSONAtomically(restoreMarkerPath(store), map[string]string{"started_at": time.Now().UTC().Format(time.RFC3339)}); err != nil {
			return result, err
		}
		// A Codex .zst fold pass that began before the marker finishes before
		// this continues; every later pass sees the marker and stops.
		gate, err := nativezst.WaitGate(ctx, store)
		if err != nil {
			return result, err
		}
		_ = gate.Close()
		// An enrollment the daemon claimed before the marker existed still
		// publishes; wait for every request to be answered first.
		if err := waitForEnrollmentRequestsDrained(ctx, store, 30*time.Minute); err != nil {
			return result, err
		}
		failed := make(map[string]string)
		// Files published while earlier ones were restored are picked up by
		// the next round; a file that keeps failing is reported once.
		for round := 0; round < 3; round++ {
			current, err := mountfs.ManagedNamespaceSnapshotFromStore(store)
			if err != nil {
				return result, err
			}
			pending := make([]string, 0)
			for id, route := range current.Routes {
				if _, alreadyFailed := failed[id]; route != "" && !alreadyFailed {
					pending = append(pending, id)
				}
			}
			if len(pending) == 0 {
				break
			}
			sort.Strings(pending)
			for _, id := range pending {
				if err := ctx.Err(); err != nil {
					return result, err
				}
				err := runEnrollmentCommand(ctx, []string{
					"fs", "rollback", id, "--canonical-namespace", "--apply",
					"--codex-home", home, "--store", store, "--mount", mount, "--native-root", nativeRoot,
				})
				if err != nil {
					failed[id] = err.Error()
					continue
				}
				result.Restored = append(result.Restored, id)
			}
		}
		for id, reason := range failed {
			result.Failed = append(result.Failed, fmt.Sprintf("%s: %s", id, reason))
		}
		sort.Strings(result.Failed)
		if err := runEnrollmentCommand(ctx, []string{"fs", "native-zst", "restore", "--all", "--apply", "--codex-home", home, "--store", store, "--native-root", nativeRoot}); err != nil {
			result.Failed = append(result.Failed, fmt.Sprintf("native .zst restore: %v", err))
		}
	}
	// Readiness is decided from the store as it is now, twice a moment apart:
	// a background fold that passed its pause check just before the marker
	// was written finishes within milliseconds and shows up in the second.
	var namedLeft, nativeWork int
	ready := func() (bool, error) {
		final, err := mountfs.ManagedNamespaceSnapshotFromStore(store)
		if err != nil {
			return false, err
		}
		states, issues, err := vfs.DiscoverSessionStatesDetailedReadOnly(store)
		if err != nil {
			return false, err
		}
		result.ManagedLeft = len(states) + len(issues)
		namedLeft, result.Hidden = 0, 0
		for id, route := range final.Routes {
			if route != "" {
				namedLeft++
			} else if !managedObjectGone(store, id, true, false) {
				result.Hidden++
			}
		}
		// Native replacements are ordinary files already; they need no restore.
		nativeWork = final.Cleanups + foldedNativeZstCount(ctx, store, nativeRoot)
		if final.Moving {
			nativeWork++
		}
		return result.ManagedLeft == 0 && namedLeft == 0 && result.Hidden == 0 && nativeWork == 0 &&
			len(final.Unresolved) == 0 && !enrollmentRequestsPending(store), nil
	}
	first, err := ready()
	if err != nil {
		return result, err
	}
	if apply && first {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(2 * time.Second):
		}
		if first, err = ready(); err != nil {
			return result, err
		}
	}
	result.Ready = apply && len(result.Failed) == 0 && first
	if len(result.Failed) != 0 {
		return result, fmt.Errorf("%d restore step(s) failed; the files are still served by CodexFold and nothing was lost", len(result.Failed))
	}
	if apply && !result.Ready {
		return result, fmt.Errorf("not ready to deactivate: %d managed state(s), %d named file(s), %d deletion(s) and %d native step(s) left; keep `fs serve` running and retry", result.ManagedLeft, namedLeft, result.Hidden, nativeWork)
	}
	return result, nil
}

// Namespace operator commands. The daemon is the only writer of the
// namespace, so `resolve` drops a request the daemon executes.

type namespaceRequest struct {
	Op    string `json:"op"`
	ID    string `json:"id"`
	Route string `json:"route"`
}

func namespaceRequestDirectory(store string) string {
	return filepath.Join(filepath.Clean(store), "fs", "requests", "namespace")
}

func processNamespaceRequests(filesystem *mountfs.Filesystem, store string) error {
	directory := namespaceRequestDirectory(store)
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || strings.HasPrefix(name, ".") || filepath.Ext(name) != ".json" || strings.HasSuffix(name, ".result.json") {
			continue
		}
		path := filepath.Join(directory, name)
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var request namespaceRequest
		outcome := map[string]string{"at": time.Now().UTC().Format(time.RFC3339)}
		if json.Unmarshal(data, &request) != nil || request.Op != "resolve" {
			outcome["error"] = "unsupported namespace request"
		} else if err := filesystem.ResolveManagedRoute(request.ID, request.Route); err != nil {
			outcome["error"] = err.Error()
		} else {
			outcome["resolved"] = request.ID + " -> " + request.Route
		}
		if err := writeJSONAtomically(filepath.Join(directory, name[:len(name)-5]+".result.json"), outcome); err != nil {
			return err
		}
		_ = os.Remove(path)
	}
	return nil
}

func newFSNamespaceBackfillCommand() *cobra.Command {
	var codexHome, storeDir, mountPoint, nativeRoot string
	command := &cobra.Command{
		Use:   "backfill",
		Short: "Show how legacy managed sessions would be named (read-only; the daemon applies it at start)",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			home, err := codex.ResolveHome(codexHome)
			if err != nil {
				return err
			}
			store := resolveFoldStore(home, storeDir)
			if nativeRoot == "" {
				nativeRoot = filepath.Join(home, "fold-native")
			}
			snapshot, err := mountfs.ManagedNamespaceSnapshotFromStore(store)
			if err != nil {
				return err
			}
			deletions, err := vfs.DiscoverSessionDeletions(store)
			if err != nil {
				return err
			}
			states, issues, err := vfs.DiscoverSessionStatesDetailedReadOnly(store)
			if err != nil {
				return err
			}
			states, issues = filterDeletedSessionMetadata(states, issues, deletedSessionIDs(deletions))
			extras := routeBackfillExtras{Issues: issues}
			deleted := deletedSessionIDs(deletions)
			if registry, err := LoadManagedSessionRegistry(store); err == nil {
				for _, entry := range registry.Entries {
					if _, gone := deleted[entry.ID]; !gone {
						extras.Registered = append(extras.Registered, entry.ID)
					}
				}
			}
			return writeJSON(command, planRouteBackfill(home, defaultMountPoint(home, mountPoint), store, nativeRoot, snapshot, states, extras))
		},
	}
	command.Flags().StringVar(&codexHome, "codex-home", "", "Codex home directory; defaults to CODEX_HOME or ~/.codex")
	command.Flags().StringVar(&storeDir, "store", "", "Fold store directory; defaults to <codex-home>/fold-store")
	command.Flags().StringVar(&mountPoint, "mount", "", "Mounted CodexFold filesystem path; defaults to <codex-home>/fold-fs")
	command.Flags().StringVar(&nativeRoot, "native-root", "", "Native rollout root; defaults to <codex-home>/fold-native")
	return command
}

func newFSNamespaceResolveCommand() *cobra.Command {
	var codexHome, storeDir string
	var route string
	var timeout time.Duration
	command := &cobra.Command{
		Use:   "resolve <session-id>",
		Short: "Give an unresolved managed session a free route (executed by the running daemon)",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			home, err := codex.ResolveHome(codexHome)
			if err != nil {
				return err
			}
			store := resolveFoldStore(home, storeDir)
			if !validSessionID(args[0]) {
				return errors.New("unsafe session id")
			}
			token, err := newEnrollmentID()
			if err != nil {
				return err
			}
			directory := namespaceRequestDirectory(store)
			if err := writeJSONAtomically(filepath.Join(directory, token+".json"), namespaceRequest{Op: "resolve", ID: args[0], Route: route}); err != nil {
				return err
			}
			deadline := time.Now().Add(timeout)
			resultPath := filepath.Join(directory, token+".result.json")
			for time.Now().Before(deadline) {
				if data, err := os.ReadFile(resultPath); err == nil {
					_ = os.Remove(resultPath)
					var outcome map[string]string
					if err := json.Unmarshal(data, &outcome); err != nil {
						return err
					}
					if outcome["error"] != "" {
						return errors.New(outcome["error"])
					}
					_, err := fmt.Fprintln(command.OutOrStdout(), outcome["resolved"])
					return err
				}
				select {
				case <-command.Context().Done():
					return command.Context().Err()
				case <-time.After(200 * time.Millisecond):
				}
			}
			_ = os.Remove(filepath.Join(directory, token+".json"))
			return errors.New("the daemon did not answer; is `fs serve` running?")
		},
	}
	command.Flags().StringVar(&codexHome, "codex-home", "", "Codex home directory; defaults to CODEX_HOME or ~/.codex")
	command.Flags().StringVar(&storeDir, "store", "", "Fold store directory; defaults to <codex-home>/fold-store")
	command.Flags().StringVar(&route, "route", "", "Route, such as /sessions/2026/01/02/file.jsonl, to publish the session at")
	command.Flags().DurationVar(&timeout, "timeout", 30*time.Second, "How long to wait for the daemon")
	_ = command.MarkFlagRequired("route")
	return command
}

// enrollmentRequestsPending reports a request that is waiting or being worked
// on by the daemon.
func enrollmentRequestsPending(store string) bool {
	entries, err := os.ReadDir(enrollmentRequestDirectory(store))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		// Unknown counts as pending: readiness must never be guessed.
		return true
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".result.json") {
			continue
		}
		if strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".working") {
			return true
		}
	}
	return false
}

func waitForEnrollmentRequestsDrained(ctx context.Context, store string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for enrollmentRequestsPending(store) {
		if time.Now().After(deadline) {
			return errors.New("enrollment requests are still being worked on; retry restore-all once they finish")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nil
}

// foldedNativeZstCount counts Codex .zst files whose data still lives in the
// store: any file carrying the fold marker, whatever it was renamed to, and a
// converted file that lost its marker (found through the conversion journal).
// A walk that cannot inspect everything counts as unfinished work.
func foldedNativeZstCount(ctx context.Context, store, nativeRoot string) int {
	source := nativezst.NewSource(store, storePacks{})
	defer source.Close()
	outstanding, err := nativezst.FindOutstanding(ctx, store, nativeRoot, source)
	if err != nil {
		return 1
	}
	return outstanding.Count()
}
