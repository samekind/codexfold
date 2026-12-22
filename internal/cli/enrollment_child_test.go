package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/launcher"
	"github.com/samekind/codexfold/internal/pack"
)

// childTestEnvironment makes the test binary behave as a codexfold child.
const childTestEnvironment = "CODEXFOLD_TEST_CHILD"

// runTestChild is what a child started by these tests does instead of running
// the tests: it writes a half-finished build and waits to be stopped.
func runTestChild(mode string, args []string) {
	store := enrollmentStoreArgument(args)
	if mode == "half-built" {
		if err := os.MkdirAll(filepath.Join(store, "packs", ".generation-1"), 0o700); err != nil {
			os.Exit(3)
		}
	}
	_ = os.WriteFile(filepath.Join(store, "started"), []byte(os.Getenv("GOMAXPROCS")+"\n"+os.Getenv(launcher.ParentPIDEnvironment)), 0o600)
	if mode == "finish" {
		_, _ = os.Stdout.WriteString("output")
		os.Exit(0)
	}
	time.Sleep(time.Minute)
	os.Exit(4)
}

func childStore(t *testing.T, mode string) string {
	t.Helper()
	store := t.TempDir()
	t.Setenv(childTestEnvironment, mode)
	return store
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	t.Fatalf("%s never appeared", path)
}

func TestStoppingAChildEndsItAtOnceAndRemovesItsPartialBuild(t *testing.T) {
	for _, background := range []bool{false, true} {
		store := childStore(t, "half-built")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if background {
			ctx = withBackgroundWork(ctx)
		}
		finished := make(chan error, 1)
		go func() {
			_, err := runEnrollmentChild(ctx, []string{"pack", "build", "--store", store})
			finished <- err
		}()
		waitForFile(t, filepath.Join(store, "started"))
		stopped := time.Now()
		cancel()
		select {
		case err := <-finished:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("stopped child error = %v", err)
			}
		case <-time.After(enrollmentChildStopGrace + 20*time.Second):
			t.Fatal("the child outlived its stop")
		}
		if took := time.Since(stopped); took > enrollmentChildStopGrace/2 {
			t.Fatalf("stopping took %s", took)
		}
		if left, err := os.ReadDir(filepath.Join(store, "packs")); err != nil || len(left) != 0 {
			t.Fatalf("a stopped build left %v, %v", left, err)
		}
	}
}

func TestAFillingDiskStopsFoldsAndBuildsButNothingElse(t *testing.T) {
	previousAvailable, previousPoll := availableStoreBytes, diskSpacePollInterval
	availableStoreBytes = func(string) (int64, error) { return 1 << 10, nil }
	diskSpacePollInterval = 20 * time.Millisecond
	t.Cleanup(func() { availableStoreBytes, diskSpacePollInterval = previousAvailable, previousPoll })

	store := childStore(t, "half-built")
	_, err := runEnrollmentChild(context.Background(), []string{"pack", "build", "--store", store})
	if !errors.Is(err, errDiskFilling) || !strings.Contains(err.Error(), "free-space-reserve") {
		t.Fatalf("build on a filling disk = %v", err)
	}
	if left, err := os.ReadDir(filepath.Join(store, "packs")); err == nil && len(left) != 0 {
		t.Fatalf("a build stopped for space left %v", left)
	}

	// Checking and collecting are how space comes back.
	t.Setenv(childTestEnvironment, "finish")
	if output, err := runEnrollmentChild(context.Background(), []string{"pack", "collect", "--store", store}); err != nil || string(output) != "output" {
		t.Fatalf("collecting on a filling disk = %q, %v", output, err)
	}
}

func TestBackgroundChildrenUseFewThreadsAndForegroundOnesAreLeftAlone(t *testing.T) {
	t.Setenv("GOMAXPROCS", "7")
	t.Setenv(launcher.ParentPIDEnvironment, "1")
	for want, ctx := range map[string]context.Context{
		"7\n":                       context.Background(),
		backgroundChildProcs + "\n": withBackgroundWork(context.Background()),
	} {
		store := childStore(t, "finish")
		if _, err := runEnrollmentChild(ctx, []string{"pack", "doctor", "--store", store}); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(store, "started")); err != nil || string(got) != want {
			t.Fatalf("child environment = %q, %v, want %q", got, err, want)
		}
	}
}

func TestBackgroundCommandKeepsTheCommandAndItsArguments(t *testing.T) {
	program, arguments := backgroundCommand("/some/codexfold", []string{"pack", "build"})
	whole := append([]string{program}, arguments...)
	if got := strings.Join(whole[len(whole)-3:], " "); got != "/some/codexfold pack build" {
		t.Fatalf("background command = %v", whole)
	}
	if program != "/some/codexfold" {
		if _, err := exec.LookPath(program); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAWithdrawnRequestStopsTheFoldAndLeavesTheFileAlone(t *testing.T) {
	content := []byte("{\"type\":\"session_meta\"}\n{\"value\":\"withdrawn\"}\n")
	filesystem, home, store, route, nativePath := daemonEnrollmentFixture(t, content)
	id := writeEnrollmentRequestForTest(t, store, route, nativePath)
	folding := make(chan struct{})
	runEnrollmentCommand = func(ctx context.Context, args []string) error {
		if args[0] != "fold" {
			return nil
		}
		close(folding)
		<-ctx.Done()
		return context.Cause(ctx)
	}
	go func() {
		<-folding
		_ = os.WriteFile(filepath.Join(enrollmentRequestDirectory(store), id+withdrawnSuffix), nil, 0o600)
	}()
	finished := make(chan error, 1)
	go func() { finished <- processEnrollmentRequests(context.Background(), filesystem, home, store) }()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the daemon kept folding for a submitter that gave up")
	}
	if result := readEnrollmentResultForTest(t, store, id); result.Committed || !result.Rejected {
		t.Fatalf("withdrawn request result = %+v", result)
	}
	if got, err := os.ReadFile(nativePath); err != nil || string(got) != string(content) {
		t.Fatalf("the native file changed: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(enrollmentRequestDirectory(store), id+withdrawnSuffix)); !os.IsNotExist(err) {
		t.Fatalf("the withdrawal was not cleared: %v", err)
	}
	if _, err := os.Stat(fold.ManifestPath(store, id)); !os.IsNotExist(err) {
		t.Fatalf("a withdrawn fold left a manifest: %v", err)
	}
}

// A pack that was refused for space must not also stop the step that gives
// space back.
func TestCollectingOldGenerationsNeedsOnlyAHealthyStore(t *testing.T) {
	home, store := t.TempDir(), ""
	store = filepath.Join(home, "fold-store")
	seedPublishedPackForTest(t, home, store)
	for range 2 {
		if _, err := pack.Build(context.Background(), store, pack.BuildOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if before := countPackGenerationDirectories(t, store); before != 3 {
		t.Fatalf("generations before = %d", before)
	}
	root := NewRootCommand()
	root.SetArgs([]string{"pack", "collect", "--store", store})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if after := countPackGenerationDirectories(t, store); after >= 3 {
		t.Fatalf("generations after = %d", after)
	}
}
