package pack

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/storage"
	"github.com/samekind/codexfold/internal/vfs"
)

func TestRetireLooseYieldsToForegroundAndCanResume(t *testing.T) {
	root := t.TempDir()
	source := bytes.Repeat([]byte("foreground retirement bytes\n"), 1000)
	refs := putObjects(t, root, source)
	writeManifest(t, root, "session", refs)
	if _, err := Build(context.Background(), root, BuildOptions{}); err != nil {
		t.Fatal(err)
	}
	state := persistManagedManifestFixture(t, root, "session", source)
	manifest, err := fold.LoadManifest(root, "session")
	if err != nil {
		t.Fatal(err)
	}
	resolver, err := Open(root, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer resolver.Close()
	session, err := vfs.OpenSession(context.Background(), vfs.SessionOptions{Root: root, ManifestPath: state.ManifestPath, Manifest: manifest, Reader: resolver, NativeSnapshot: state.NativeSnapshot})
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	background := make(chan error, 1)
	go func() {
		_, err := RetireLoose(context.Background(), root, RetireLooseOptions{Apply: true, BeforeRemove: func(string) error {
			close(ready)
			// Keep the verified deletion boundary open until the foreground has
			// actually requested priority, then allow the watcher to cancel it.
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				entries, _ := os.ReadDir(root + "/fs/maintenance")
				for _, entry := range entries {
					if len(entry.Name()) > 6 && entry.Name()[len(entry.Name())-6:] == ".yield" {
						time.Sleep(30 * time.Millisecond)
						return nil
					}
				}
				time.Sleep(time.Millisecond)
			}
			return errors.New("foreground did not request maintenance yielding")
		}})
		background <- err
	}()
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("retirement did not reach its deletion boundary")
	}
	writer, err := session.OpenForegroundWriter()
	if err != nil {
		t.Fatalf("foreground writer did not preempt real retirement: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-background; !errors.Is(err, storage.ErrManagedSessionBusy) {
		t.Fatalf("yield did not defer retirement: %v", err)
	}
	if _, err := os.Stat(fold.NewObjectStore(root).ObjectPath(refs[0].SHA256)); err != nil {
		t.Fatalf("cancelled retirement removed its uncommitted candidate: %v", err)
	}
	result, err := RetireLoose(context.Background(), root, RetireLooseOptions{Apply: true})
	if err != nil || result.RetiredCount != 1 {
		t.Fatalf("yielded cleanup could not resume: result=%+v err=%v", result, err)
	}
}

// A folded session Codex keeps open, for reading or writing, must not stop old
// pack generations from being removed. Only the generation its resolver is
// bound to stays, and only until the session closes.
func TestPackGCRemovesOldGenerationsWhileASessionIsOpenForWriting(t *testing.T) {
	root := t.TempDir()
	source := []byte("pack GC foreground bytes\n")
	refs := putObjects(t, root, source)
	writeManifest(t, root, "session", refs)
	first, err := Build(context.Background(), root, BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	resolver, err := Open(root, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	state := persistManagedManifestFixture(t, root, "session", source)
	second, err := Build(context.Background(), root, BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	writeManifest(t, root, "other", putObjects(t, root, []byte("a later fold\n")))
	third, err := Build(context.Background(), root, BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Generation == second.Generation || second.Generation == third.Generation {
		t.Fatalf("test needs three generations: %s %s %s", first.Generation, second.Generation, third.Generation)
	}
	manifest, err := fold.LoadManifest(root, "session")
	if err != nil {
		t.Fatal(err)
	}
	session, err := vfs.OpenSession(context.Background(), vfs.SessionOptions{Root: root, ManifestPath: state.ManifestPath, Manifest: manifest, Reader: resolver, NativeSnapshot: state.NativeSnapshot})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := session.OpenForegroundWriter()
	if err != nil {
		t.Fatal(err)
	}
	collect := func() storage.StorageGCResult {
		t.Helper()
		result, err := storage.Collect(context.Background(), storage.GCOptions{
			StoreDir: root, Apply: true, KeepPackGenerations: 1,
			AuthorizePackGenerationRemoval: NewGenerationRemovalAuthorizer(root),
		})
		if err != nil {
			t.Fatalf("pack cleanup with an open session: %v", err)
		}
		return result
	}
	collect()
	if _, err := os.Stat(filepath.Join(root, "packs", second.Generation)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an unused old generation survived cleanup while a session was open: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "packs", first.Generation)); err != nil {
		t.Fatalf("the generation an open session reads was removed: %v", err)
	}
	if current, err := CurrentGeneration(root); err != nil || current != third.Generation {
		t.Fatalf("cleanup changed CURRENT: %q %v", current, err)
	}
	if err := errors.Join(writer.Close(), resolver.Close()); err != nil {
		t.Fatal(err)
	}
	collect()
	if _, err := os.Stat(filepath.Join(root, "packs", first.Generation)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a released generation survived cleanup: %v", err)
	}
}

func buildGenerations(t *testing.T, root string, count int) []string {
	t.Helper()
	var generations []string
	for index := 0; index < count; index++ {
		session := "session-" + string(rune('a'+index))
		writeManifest(t, root, session, putObjects(t, root, []byte(session+" bytes\n")))
		built, err := Build(context.Background(), root, BuildOptions{})
		if err != nil {
			t.Fatal(err)
		}
		generations = append(generations, built.Generation)
	}
	return generations
}

func countSurvivalProofs(t *testing.T) *int {
	t.Helper()
	previousWindow, previousHook := storage.MetadataSettleWindow, survivalProofRuns
	storage.MetadataSettleWindow = 0
	runs := 0
	survivalProofRuns = func() { runs++ }
	t.Cleanup(func() { storage.MetadataSettleWindow, survivalProofRuns = previousWindow, previousHook })
	return &runs
}

// The surviving-storage proof reads back every manifest. It does not depend on
// which old generation goes, so one pass proves it once, not once or twice per
// generation.
func TestPackGCSharesOneSurvivalProofAcrossGenerations(t *testing.T) {
	root := t.TempDir()
	buildGenerations(t, root, 4)
	runs := countSurvivalProofs(t)
	result, err := storage.Collect(context.Background(), storage.GCOptions{
		StoreDir: root, Apply: true, KeepPackGenerations: 1,
		AuthorizePackGenerationRemoval: NewGenerationRemovalAuthorizer(root),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.RemovedCount != 3 {
		t.Fatalf("removed %d generations, want 3: %#v", result.RemovedCount, result)
	}
	if *runs != 1 {
		t.Fatalf("surviving-storage proofs = %d, want 1", *runs)
	}
}

func TestPackGCProvesAgainWhenAManifestChangesMidPass(t *testing.T) {
	root := t.TempDir()
	buildGenerations(t, root, 3)
	runs := countSurvivalProofs(t)
	staged := 0
	result, err := storage.Collect(context.Background(), storage.GCOptions{
		StoreDir: root, Apply: true, KeepPackGenerations: 1,
		AuthorizePackGenerationRemoval: NewGenerationRemovalAuthorizer(root),
		BeforePackStage: func(storage.GCCandidate) error {
			staged++
			if staged == 1 {
				writeManifest(t, root, "late", putObjects(t, root, []byte("written during cleanup\n")))
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.RemovedCount != 2 {
		t.Fatalf("removed %d generations, want 2: %#v", result.RemovedCount, result)
	}
	if *runs != 2 {
		t.Fatalf("surviving-storage proofs = %d, want 2 after a manifest changed", *runs)
	}
}

// Removing an old generation drops a hard link to the pack files it shares with
// CURRENT, which moves their change time. That must not void the shared proof,
// while any write to their bytes must.
func TestSurvivalStampIgnoresLinkCountButNotContent(t *testing.T) {
	root := t.TempDir()
	generations := buildGenerations(t, root, 1)
	current := generations[0]
	previousWindow := storage.MetadataSettleWindow
	storage.MetadataSettleWindow = 0
	t.Cleanup(func() { storage.MetadataSettleWindow = previousWindow })
	entries, err := os.ReadDir(filepath.Join(root, "packs", current))
	if err != nil {
		t.Fatal(err)
	}
	var packFile string
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".pack" {
			packFile = filepath.Join(root, "packs", current, entry.Name())
		}
	}
	if packFile == "" {
		t.Fatal("generation has no pack file")
	}
	stamp := func() string {
		t.Helper()
		value, _, err := survivalStamp(context.Background(), root, current, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := stamp()
	link := filepath.Join(t.TempDir(), "shared.pack")
	if err := os.Link(packFile, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if after := stamp(); after != before {
		t.Fatal("a hard link coming and going changed the surviving-storage stamp")
	}
	file, err := os.OpenFile(packFile, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	_, writeErr := file.Write([]byte{0})
	if err := errors.Join(writeErr, file.Close()); err != nil {
		t.Fatal(err)
	}
	if after := stamp(); after == before {
		t.Fatal("a write to a current pack file left the surviving-storage stamp unchanged")
	}
}
