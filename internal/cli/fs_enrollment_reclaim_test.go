package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/samekind/codexfold/internal/enroll"
	"github.com/samekind/codexfold/internal/storage"
	"github.com/samekind/codexfold/internal/vfs"
)

func TestEnrollmentRemainingWaitingExcludesCompletedSessions(t *testing.T) {
	result := FSEnrollmentApplyResult{
		Plan: enroll.Plan{Decisions: []enroll.Decision{
			{Selected: true},
			{Reasons: []enroll.Reason{enroll.ReasonBatchLimit}},
		}},
	}
	for applied, want := range map[int]int{0: 2, 1: 1, 2: 0, 3: 0} {
		result.Apply.Applied = applied
		if got := enrollmentRemainingWaiting(result); got != want {
			t.Fatalf("applied=%d waiting=%d want=%d", applied, got, want)
		}
	}
}

func TestEnrollmentFailureKindExplainsBudgetAndStorageBlockers(t *testing.T) {
	for _, test := range []struct {
		err  error
		want string
	}{
		{errors.New("pack build rejected by [temporary-budget]"), "budget"},
		{errors.New("pack doctor reported 95 issue(s)"), "storage"},
		{errors.New("transient command failure"), "operation"},
		{nil, ""},
	} {
		if got := enrollmentFailureKind(test.err); got != test.want {
			t.Fatalf("error=%v kind=%q want=%q", test.err, got, test.want)
		}
	}
}

func TestPeriodicEnrollmentDeferredReclaimStaysIncompleteWithoutError(t *testing.T) {
	oldRunner := runServiceEnrollmentCycle
	t.Cleanup(func() { runServiceEnrollmentCycle = oldRunner })
	store := t.TempDir()
	runServiceEnrollmentCycle = func(_ context.Context, _ enrollmentFlags, hooks enrollmentApplyHooks) (FSEnrollmentApplyResult, error) {
		hooks.reportProgress(5, 6)
		return FSEnrollmentApplyResult{Maintenance: FSEnrollmentMaintenanceResult{ReclaimDeferred: true}}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runPeriodicEnrollment(ctx, enrollmentFlags{storeDir: store}, time.Minute, nil)
	}()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(3 * enrollmentPolicyPollInterval)
	for time.Now().Before(deadline) {
		progress, err := enroll.LoadProgress(enroll.ProgressPath(store))
		if err == nil && progress.Phase == enroll.PhaseWaitingReclaim {
			if progress.CycleDone != 5 || progress.CycleTotal != 6 || progress.LastError != "" || progress.ErrorKind != "" {
				t.Fatalf("deferred cleanup reported failure/completion: %+v", progress)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	progress, err := enroll.LoadProgress(enroll.ProgressPath(store))
	t.Fatalf("deferred cleanup was not published: progress=%#v error=%v", progress, err)
}

func TestEnrollmentReclaimProgressWaitsForMaintenance(t *testing.T) {
	for _, failure := range []string{"", "retire-native", "retire-loose", "gc", "busy"} {
		name := failure
		if name == "" {
			name = "success"
		}
		t.Run(name, func(t *testing.T) {
			home, store, nativeRoot, rollout := nativeEnrollmentFixture(t, true)
			allowEnrollmentWriterProbe(t)
			allowEnrollmentNamespaceReadiness(t)
			markCandidatesStable(t, home, nativeRoot, store)
			fakeEnrollmentDaemon(t, nil)
			oldProbe, oldRunner := mountHealthProbe, runEnrollmentCommand
			oldDiscover, oldGC := discoverEnrollmentSessionStates, runEnrollmentStorageGC
			t.Cleanup(func() {
				mountHealthProbe, runEnrollmentCommand = oldProbe, oldRunner
				discoverEnrollmentSessionStates, runEnrollmentStorageGC = oldDiscover, oldGC
			})
			mountHealthProbe = func(string) error { return nil }
			discoverEnrollmentSessionStates = func(string) ([]vfs.SessionState, error) {
				return []vfs.SessionState{{SessionID: "session", NativeSnapshot: vfs.NativeFile{Path: rollout}}}, nil
			}
			var points [][2]int
			var maintenanceCalls []string
			assertIncomplete := func() {
				t.Helper()
				if len(points) == 0 || points[len(points)-1][0] >= points[len(points)-1][1] {
					t.Fatalf("maintenance must not report completion early, progress=%v", points)
				}
			}
			runEnrollmentCommand = func(_ context.Context, args []string) error {
				if len(args) > 1 && (args[1] == "retire-native" || args[1] == "retire-loose") {
					assertIncomplete()
					maintenanceCalls = append(maintenanceCalls, args[1])
					if failure == "busy" && args[1] == "retire-loose" {
						return storage.ErrManagedSessionBusy
					}
					if args[1] == failure {
						return errors.New("injected maintenance failure")
					}
				}
				return nil
			}
			runEnrollmentStorageGC = func(context.Context, string) (storage.StorageGCResult, error) {
				assertIncomplete()
				maintenanceCalls = append(maintenanceCalls, "gc")
				if failure == "gc" {
					return storage.StorageGCResult{}, errors.New("injected maintenance failure")
				}
				return storage.StorageGCResult{RemovedCount: 1}, nil
			}
			result, err := applyEnrollmentCycle(context.Background(), nativeEnrollmentFlags(home, store, nativeRoot, 1),
				enrollmentApplyHooks{onProgress: func(done, total int) { points = append(points, [2]int{done, total}) }})
			if result.Apply.Applied != 1 {
				t.Fatalf("applied=%d", result.Apply.Applied)
			}
			// One daemon enrollment, pack build, pack verification and the final
			// doctor (4), then native retirement, loose retirement and GC (3).
			wantLast := 7
			if failure == "busy" {
				wantLast = 6
				if err != nil || !result.Maintenance.ReclaimDeferred {
					t.Fatalf("live writer should defer cleanup, result=%+v err=%v", result, err)
				}
			} else if failure != "" {
				wantLast = 6
				if err == nil || !strings.Contains(err.Error(), "injected maintenance failure") {
					t.Fatalf("missing maintenance error: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			var want [][2]int
			for done := 0; done <= 4; done++ {
				want = append(want, [2]int{done, 7})
			}
			for done := 4; done <= wantLast; done++ {
				want = append(want, [2]int{done, 7})
			}
			if !reflect.DeepEqual(points, want) {
				t.Fatalf("progress=%v, want=%v", points, want)
			}
			if !reflect.DeepEqual(maintenanceCalls, []string{"retire-native", "retire-loose", "gc"}) {
				t.Fatalf("maintenance commands=%v", maintenanceCalls)
			}
		})
	}
}

func TestEnrollmentRetriesLooseAfterWriterClosesWithoutNewFold(t *testing.T) {
	oldDiscover, oldRunner, oldGC := discoverEnrollmentSessionStates, runEnrollmentCommand, runEnrollmentStorageGC
	t.Cleanup(func() {
		discoverEnrollmentSessionStates, runEnrollmentCommand, runEnrollmentStorageGC = oldDiscover, oldRunner, oldGC
	})
	store := t.TempDir()
	if err := os.MkdirAll(filepath.Join(store, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "objects", "pending.zst"), []byte("test pending object"), 0o600); err != nil {
		t.Fatal(err)
	}
	discoverEnrollmentSessionStates = func(string) ([]vfs.SessionState, error) { return []vfs.SessionState{{SessionID: "retired"}}, nil }
	busy := true
	calls := 0
	runEnrollmentCommand = func(_ context.Context, args []string) error {
		if args[1] != "retire-loose" {
			t.Fatalf("unexpected command %v", args)
		}
		calls++
		if busy {
			return storage.ErrManagedSessionBusy
		}
		return nil
	}
	runEnrollmentStorageGC = func(context.Context, string) (storage.StorageGCResult, error) {
		if busy {
			return storage.StorageGCResult{}, storage.ErrManagedSessionBusy
		}
		return storage.StorageGCResult{}, nil
	}
	first, err := runEnrollmentMaintenance(context.Background(), t.TempDir(), store, 0, true)
	if err != nil || !first.ReclaimDeferred || first.LooseRetirementRan {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	busy = false
	second, err := runEnrollmentMaintenance(context.Background(), t.TempDir(), store, 0, true)
	if err != nil || second.ReclaimDeferred || !second.LooseRetirementRan || calls != 2 {
		t.Fatalf("retry=%+v calls=%d err=%v", second, calls, err)
	}
}

func TestEnrollmentResumesUnpackedManifestBeforeAnyRetirement(t *testing.T) {
	for _, buildFailure := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "budget-refused"}[buildFailure], func(t *testing.T) {
			store := t.TempDir()
			if err := os.MkdirAll(filepath.Join(store, "packs"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(store, "manifests"), 0o700); err != nil {
				t.Fatal(err)
			}
			current := filepath.Join(store, "packs", "CURRENT")
			if err := os.WriteFile(current, []byte("old-generation\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-time.Hour)
			if err := os.Chtimes(current, old, old); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(store, "manifests", "pending.json"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			oldDiscover, oldRunner := discoverEnrollmentSessionStates, runEnrollmentCommand
			t.Cleanup(func() {
				discoverEnrollmentSessionStates, runEnrollmentCommand = oldDiscover, oldRunner
			})
			discoverEnrollmentSessionStates = func(string) ([]vfs.SessionState, error) { return nil, nil }
			var calls []string
			runEnrollmentCommand = func(_ context.Context, args []string) error {
				calls = append(calls, strings.Join(args[:2], " "))
				if buildFailure {
					return errors.New("storage budget exceeded: temporary-budget")
				}
				return nil
			}
			var progress [][2]int
			result, err := runEnrollmentMaintenanceWithProgress(context.Background(), t.TempDir(), store, 0, true, func(done, total, _ int) {
				progress = append(progress, [2]int{done, total})
			})
			if buildFailure {
				if err == nil || !strings.Contains(err.Error(), "temporary-budget") || result.PackRecovered || !reflect.DeepEqual(calls, []string{"pack build"}) {
					t.Fatalf("budget refusal must preserve pending data: result=%+v calls=%v err=%v", result, calls, err)
				}
				return
			}
			if err != nil || !result.PackRecovered || !reflect.DeepEqual(calls, []string{"pack build"}) {
				t.Fatalf("pending pack was not resumed before retirement: result=%+v calls=%v err=%v", result, calls, err)
			}
			if len(progress) == 0 || progress[len(progress)-1] != [2]int{3, 3} {
				t.Fatalf("recovery progress=%v", progress)
			}
		})
	}
}

func TestEnrollmentRebuildsWhenPackProofFindsAnOlderUnpackedManifest(t *testing.T) {
	store := t.TempDir()
	if err := os.MkdirAll(filepath.Join(store, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "objects", "pending.zst"), []byte("pending"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldDiscover, oldRunner, oldGC := discoverEnrollmentSessionStates, runEnrollmentCommand, runEnrollmentStorageGC
	t.Cleanup(func() {
		discoverEnrollmentSessionStates, runEnrollmentCommand, runEnrollmentStorageGC = oldDiscover, oldRunner, oldGC
	})
	discoverEnrollmentSessionStates = func(string) ([]vfs.SessionState, error) { return []vfs.SessionState{{SessionID: "managed"}}, nil }
	var calls []string
	runEnrollmentCommand = func(_ context.Context, args []string) error {
		calls = append(calls, strings.Join(args[:2], " "))
		if len(calls) == 1 {
			return errors.New("pack doctor reported 95 issue(s)")
		}
		return nil
	}
	runEnrollmentStorageGC = func(context.Context, string) (storage.StorageGCResult, error) { return storage.StorageGCResult{}, nil }
	result, err := runEnrollmentMaintenance(context.Background(), t.TempDir(), store, 0, true)
	if err != nil || !result.PackRecovered || !result.LooseRetirementRan {
		t.Fatalf("fallback recovery result=%+v err=%v", result, err)
	}
	want := []string{"pack retire-loose", "pack build", "pack retire-loose"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("recovery calls=%v want=%v", calls, want)
	}
}

func TestEnrollmentReclaimCancellationStopsRemainingWork(t *testing.T) {
	for _, cancelAt := range []string{"before", "retire-native", "retire-loose"} {
		t.Run(cancelAt, func(t *testing.T) {
			oldDiscover, oldRunner, oldGC := discoverEnrollmentSessionStates, runEnrollmentCommand, runEnrollmentStorageGC
			t.Cleanup(func() {
				discoverEnrollmentSessionStates, runEnrollmentCommand, runEnrollmentStorageGC = oldDiscover, oldRunner, oldGC
			})
			discoverEnrollmentSessionStates = func(string) ([]vfs.SessionState, error) {
				return []vfs.SessionState{
					{SessionID: "first", NativeSnapshot: vfs.NativeFile{Path: "/first"}},
					{SessionID: "second", NativeSnapshot: vfs.NativeFile{Path: "/second"}},
				}, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var calls []string
			runEnrollmentCommand = func(_ context.Context, args []string) error {
				calls = append(calls, args[1])
				if args[1] == cancelAt {
					cancel()
				}
				return nil
			}
			runEnrollmentStorageGC = func(context.Context, string) (storage.StorageGCResult, error) {
				t.Fatal("GC ran after cancellation")
				return storage.StorageGCResult{}, nil
			}
			if cancelAt == "before" {
				cancel()
			}
			_, err := runEnrollmentMaintenance(ctx, t.TempDir(), t.TempDir(), 1, true)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error=%v, want canceled", err)
			}
			var want []string
			if cancelAt == "retire-native" {
				want = []string{"retire-native"}
			}
			if cancelAt == "retire-loose" {
				want = []string{"retire-native", "retire-native", "retire-loose"}
			}
			if !reflect.DeepEqual(calls, want) {
				t.Fatalf("commands=%v, want=%v", calls, want)
			}
		})
	}
}

func TestEnrollmentReclaimRetriesCollectionWithoutNativeSnapshots(t *testing.T) {
	oldDiscover, oldRunner, oldGC := discoverEnrollmentSessionStates, runEnrollmentCommand, runEnrollmentStorageGC
	t.Cleanup(func() {
		discoverEnrollmentSessionStates, runEnrollmentCommand, runEnrollmentStorageGC = oldDiscover, oldRunner, oldGC
	})
	discoverEnrollmentSessionStates = func(string) ([]vfs.SessionState, error) {
		return []vfs.SessionState{{SessionID: "already-retired"}}, nil
	}
	runEnrollmentCommand = func(context.Context, []string) error {
		t.Fatal("no native/loose retirement is needed")
		return nil
	}
	collected := 0
	runEnrollmentStorageGC = func(context.Context, string) (storage.StorageGCResult, error) {
		collected++
		return storage.StorageGCResult{RemovedCount: 1}, nil
	}
	result, err := runEnrollmentMaintenance(context.Background(), t.TempDir(), t.TempDir(), 0, true)
	if err != nil || collected != 1 || result.StorageGC.RemovedCount != 1 {
		t.Fatalf("deferred old pack was not reconsidered: calls=%d result=%+v err=%v", collected, result, err)
	}
}

func TestEnrollmentLeavesTheStoreAloneWhenTheDaemonEnrolsNothing(t *testing.T) {
	home, store, nativeRoot, rollout := nativeEnrollmentFixture(t, true)
	allowEnrollmentWriterProbe(t)
	allowEnrollmentNamespaceReadiness(t)
	markCandidatesStable(t, home, nativeRoot, store)
	before, err := os.ReadFile(rollout)
	if err != nil {
		t.Fatal(err)
	}
	fakeEnrollmentDaemon(t, func(request enrollmentRequest) enrollmentResult {
		return enrollmentResult{ID: request.ID, Route: request.Route, Error: "retained canonical snapshot already exists"}
	})
	oldProbe, oldRunner := mountHealthProbe, runEnrollmentCommand
	oldDiscover, oldGC := discoverEnrollmentSessionStates, runEnrollmentStorageGC
	t.Cleanup(func() {
		mountHealthProbe, runEnrollmentCommand = oldProbe, oldRunner
		discoverEnrollmentSessionStates, runEnrollmentStorageGC = oldDiscover, oldGC
	})
	mountHealthProbe = func(string) error { return nil }
	discoverEnrollmentSessionStates = func(string) ([]vfs.SessionState, error) {
		t.Fatal("nothing was enrolled; there is nothing new to reclaim")
		return nil, nil
	}
	runEnrollmentCommand = func(_ context.Context, args []string) error {
		t.Fatalf("nothing was enrolled; command %v must not run", args)
		return nil
	}
	runEnrollmentStorageGC = func(context.Context, string) (storage.StorageGCResult, error) {
		t.Fatal("nothing was enrolled; GC must not run")
		return storage.StorageGCResult{}, nil
	}

	result, err := applyEnrollmentCycle(context.Background(), nativeEnrollmentFlags(home, store, nativeRoot, 1), enrollmentApplyHooks{})
	if err == nil || !strings.Contains(err.Error(), "retained canonical snapshot already exists") {
		t.Fatalf("a file the daemon could not enrol must still be reported: %v", err)
	}
	if result.Apply.Applied != 0 {
		t.Fatalf("applied=%d, want 0", result.Apply.Applied)
	}
	if data, err := os.ReadFile(rollout); err != nil || !bytes.Equal(data, before) {
		t.Fatalf("native file changed: bytes=%d err=%v", len(data), err)
	}
}

func TestEnrollmentFoldsTheRestWhenOneSessionCannotBeFolded(t *testing.T) {
	home, store, nativeRoot, _ := nativeEnrollmentFixture(t, true)
	addNativeEnrollmentCandidate(t, nativeRoot, "second", nil)
	allowEnrollmentWriterProbe(t)
	allowEnrollmentNamespaceReadiness(t)
	markCandidatesStable(t, home, nativeRoot, store)
	oldProbe, oldRunner := mountHealthProbe, runEnrollmentCommand
	oldDiscover, oldGC := discoverEnrollmentSessionStates, runEnrollmentStorageGC
	t.Cleanup(func() {
		mountHealthProbe, runEnrollmentCommand = oldProbe, oldRunner
		discoverEnrollmentSessionStates, runEnrollmentStorageGC = oldDiscover, oldGC
	})
	mountHealthProbe = func(string) error { return nil }
	discoverEnrollmentSessionStates = func(string) ([]vfs.SessionState, error) { return nil, nil }
	runEnrollmentStorageGC = func(context.Context, string) (storage.StorageGCResult, error) {
		return storage.StorageGCResult{}, nil
	}

	// One rollout is unreadable — torn JSONL, say. Every later cycle would
	// select it again, so aborting here stops folding for good.
	var committed []string
	requests := fakeEnrollmentDaemon(t, func(request enrollmentRequest) enrollmentResult {
		if strings.HasSuffix(request.Route, "rollout-second.jsonl") {
			return enrollmentResult{ID: request.ID, Route: request.Route, Error: "native rollout is not eligible for transparent routing: line 151653 is not valid JSON"}
		}
		committed = append(committed, request.Route)
		return enrollmentResult{ID: request.ID, Route: request.Route, Committed: true}
	})
	packBuilds := 0
	runEnrollmentCommand = func(_ context.Context, args []string) error {
		if len(args) > 1 && args[0] == "pack" && args[1] == "build" {
			packBuilds++
		}
		return nil
	}

	result, err := applyEnrollmentCycle(context.Background(), nativeEnrollmentFlags(home, store, nativeRoot, 2), enrollmentApplyHooks{})

	if err == nil || !strings.Contains(err.Error(), "not valid JSON") {
		t.Fatalf("the unfoldable file must still be reported: %v", err)
	}
	if len(*requests) != 2 || !reflect.DeepEqual(committed, []string{"/archived_sessions/rollout-session.jsonl"}) {
		t.Fatalf("committed = %v of %d requests, want the healthy file enrolled anyway", committed, len(*requests))
	}
	if packBuilds != 1 || result.Apply.Applied != 1 {
		t.Fatalf("pack builds = %d, applied = %d, want 1 and 1", packBuilds, result.Apply.Applied)
	}
}

// An older build could reuse a deleted id for a later file, leaving a state
// pinned to the deletion. Maintenance must leave it alone instead of failing
// every cycle on it, and still retire the snapshots of live sessions.
func TestEnrollmentMaintenanceSkipsDeletedSessionIDs(t *testing.T) {
	home, store, _, rollout := nativeEnrollmentFixture(t, true)
	oldRunner, oldDiscover, oldDeletions, oldGC := runEnrollmentCommand, discoverEnrollmentSessionStates, discoverEnrollmentSessionDeletions, runEnrollmentStorageGC
	t.Cleanup(func() {
		runEnrollmentCommand, discoverEnrollmentSessionStates, discoverEnrollmentSessionDeletions, runEnrollmentStorageGC = oldRunner, oldDiscover, oldDeletions, oldGC
	})
	discoverEnrollmentSessionStates = func(string) ([]vfs.SessionState, error) {
		return []vfs.SessionState{
			{SessionID: "live", NativeSnapshot: vfs.NativeFile{Path: rollout}},
			{SessionID: "deleted", NativeSnapshot: vfs.NativeFile{Path: rollout}},
		}, nil
	}
	discoverEnrollmentSessionDeletions = func(string) ([]vfs.SessionDeletion, error) {
		return []vfs.SessionDeletion{{SessionID: "deleted"}}, nil
	}
	var retired []string
	runEnrollmentCommand = func(_ context.Context, args []string) error {
		if len(args) > 2 && args[1] == "retire-native" {
			retired = append(retired, args[2])
			if args[2] == "deleted" {
				return errors.New("retirement request checkpoint is not in the current state lineage")
			}
		}
		return nil
	}
	runEnrollmentStorageGC = func(context.Context, string) (storage.StorageGCResult, error) {
		return storage.StorageGCResult{}, nil
	}
	result, err := runEnrollmentMaintenance(context.Background(), home, store, 0, true)
	if err != nil {
		t.Fatalf("maintenance failed on a deleted id: %v", err)
	}
	if !reflect.DeepEqual(retired, []string{"live"}) || result.NativeRetired != 1 || result.NativeCandidates != 1 {
		t.Fatalf("retired=%v result=%+v", retired, result)
	}
}
