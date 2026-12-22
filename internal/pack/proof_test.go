package pack

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/storage"
)

// recordVerifiedObjects returns the digests read back while run was working.
func recordVerifiedObjects(t *testing.T, run func()) []string {
	t.Helper()
	var digests []string
	objectVerified = func(digest string) { digests = append(digests, digest) }
	defer func() { objectVerified = nil }()
	run()
	slices.Sort(digests)
	return digests
}

func digestsOf(refs ...[]fold.ObjectRef) []string {
	var digests []string
	for _, list := range refs {
		for _, ref := range list {
			digests = append(digests, ref.SHA256)
		}
	}
	slices.Sort(digests)
	return slices.Compact(digests)
}

func uniqueValues(prefix string, count int) [][]byte {
	values := make([][]byte, count)
	for index := range values {
		values[index] = bytes.Repeat([]byte(fmt.Sprintf("%s-%d ", prefix, index)), 400)
	}
	return values
}

func buildIncremental(t *testing.T, root string) BuildResult {
	t.Helper()
	result, err := Build(context.Background(), root, BuildOptions{Incremental: true})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func currentPacks(t *testing.T, root string) []string {
	t.Helper()
	generation, err := CurrentGeneration(root)
	if err != nil {
		t.Fatal(err)
	}
	packs, err := filepath.Glob(filepath.Join(root, "packs", generation, "*.pack"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("current pack files = %v, %v", packs, err)
	}
	return packs
}

// decay changes bytes without touching the file's size or times, as a failing
// disk would.
func decay(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for index := range data {
		data[index] ^= 0x5a
	}
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
}

func TestABuildReadsBackOnlyWhatItAdded(t *testing.T) {
	root := t.TempDir()
	first := putObjects(t, root, uniqueValues("first", 6)...)
	writeManifest(t, root, "first", first)
	buildIncremental(t, root)
	if _, err := RetireLoose(context.Background(), root, RetireLooseOptions{Apply: true}); err != nil {
		t.Fatal(err)
	}

	second := putObjects(t, root, uniqueValues("second", 3)...)
	writeManifest(t, root, "second", second)
	var third BuildResult
	read := recordVerifiedObjects(t, func() { third = buildIncremental(t, root) })
	if third.ObjectCount != 9 || !slices.Equal(read, digestsOf(second)) {
		t.Fatalf("a build of %d objects read back %d, want only the 3 it added", third.ObjectCount, len(read))
	}

	read = recordVerifiedObjects(t, func() {
		report, err := ProveCurrent(context.Background(), root)
		if err != nil || report.IssueCount != 0 || report.VerifiedCount != 9 || report.VerifiedManifestCount != 2 {
			t.Fatalf("proof after the build = %+v, %v", report, err)
		}
	})
	if len(read) != 0 {
		t.Fatalf("a check right after a build read back %d objects again", len(read))
	}
	read = recordVerifiedObjects(t, func() {
		if report, err := Doctor(context.Background(), root); err != nil || report.IssueCount != 0 {
			t.Fatalf("full check = %+v, %v", report, err)
		}
	})
	if !slices.Equal(read, digestsOf(first, second)) {
		t.Fatalf("the full check read back %d objects, want all 9", len(read))
	}
}

func TestWithoutAMatchingProofEverythingIsReadBack(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, root string){
		"missing": func(t *testing.T, root string) {
			if err := os.Remove(generationProofPath(root)); err != nil {
				t.Fatal(err)
			}
		},
		"torn": func(t *testing.T, root string) {
			if err := os.WriteFile(generationProofPath(root), []byte(`{"version":1,"gen`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"another generation": func(t *testing.T, root string) {
			data, err := os.ReadFile(generationProofPath(root))
			if err != nil {
				t.Fatal(err)
			}
			current, err := CurrentGeneration(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(generationProofPath(root), bytes.Replace(data, []byte(current), []byte("gen-1"), 1), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"index rewritten": func(t *testing.T, root string) {
			path := filepath.Join(filepath.Dir(currentPacks(t, root)[0]), indexV3ObjectsFile)
			if err := os.Chtimes(path, time.Now(), time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			refs := putObjects(t, root, uniqueValues("value", 5)...)
			writeManifest(t, root, "session", refs)
			buildIncremental(t, root)
			spoil(t, root)
			read := recordVerifiedObjects(t, func() {
				if report, err := ProveCurrent(context.Background(), root); err != nil || report.IssueCount != 0 {
					t.Fatalf("proof = %+v, %v", report, err)
				}
			})
			if !slices.Equal(read, digestsOf(refs)) {
				t.Fatalf("read back %d objects, want all 5", len(read))
			}
		})
	}
}

func TestAChangedPackFileIsNeverTakenAsProven(t *testing.T) {
	root := t.TempDir()
	writeManifest(t, root, "first", putObjects(t, root, uniqueValues("first", 4)...))
	buildIncremental(t, root)
	if _, err := RetireLoose(context.Background(), root, RetireLooseOptions{Apply: true}); err != nil {
		t.Fatal(err)
	}
	path := currentPacks(t, root)[0]
	decay(t, path)
	if err := os.Chtimes(path, time.Now(), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	report, err := ProveCurrent(context.Background(), root)
	if err != nil || report.IssueCount == 0 {
		t.Fatalf("a rewritten pack file passed: %+v, %v", report, err)
	}
	current, err := CurrentGeneration(root)
	if err != nil {
		t.Fatal(err)
	}
	writeManifest(t, root, "second", putObjects(t, root, uniqueValues("second", 1)...))
	if _, err := Build(context.Background(), root, BuildOptions{Incremental: true}); err == nil {
		t.Fatal("a build carried a damaged pack file into a new generation")
	}
	if after, err := CurrentGeneration(root); err != nil || after != current {
		t.Fatalf("CURRENT moved from %s to %s, %v", current, after, err)
	}
}

func TestRereadingFindsSilentDecayAndProtectsTheOlderCopy(t *testing.T) {
	root := t.TempDir()
	writeManifest(t, root, "session", putObjects(t, root, uniqueValues("value", 4)...))
	older, err := Build(context.Background(), root, BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// A full rebuild writes its own pack files instead of linking the old ones.
	if _, err := Build(context.Background(), root, BuildOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := RetireLoose(context.Background(), root, RetireLooseOptions{Apply: true}); err != nil {
		t.Fatal(err)
	}
	if read, err := ScrubProven(context.Background(), root, time.Hour, 1<<30); err != nil || read != 0 {
		t.Fatalf("a file checked just now was read again: %d bytes, %v", read, err)
	}
	if read, err := ScrubProven(context.Background(), root, -time.Hour, 1<<30); err != nil || read == 0 {
		t.Fatalf("rereading healthy files = %d bytes, %v", read, err)
	}
	decay(t, currentPacks(t, root)[0])
	if _, err := ScrubProven(context.Background(), root, -time.Hour, 1<<30); err == nil || !strings.Contains(err.Error(), "pack doctor reported") {
		t.Fatalf("rereading a decayed file = %v", err)
	}
	if report, err := ProveCurrent(context.Background(), root); err != nil || report.IssueCount == 0 {
		t.Fatalf("the damage was forgotten: %+v, %v", report, err)
	}
	candidate := storage.GCCandidate{Kind: storage.CandidatePackGeneration, Path: filepath.Join(root, "packs", older.Generation)}
	guard, err := AuthorizeGenerationRemoval(context.Background(), root, candidate)
	if guard != nil {
		_ = guard.Close()
	}
	if err == nil {
		t.Fatal("the last good copy was offered for removal while CURRENT is damaged")
	}
}

func TestReferenceIndexIsSortedCompleteAndWithoutRepeats(t *testing.T) {
	previous := referenceRunRecords
	referenceRunRecords = 4
	t.Cleanup(func() { referenceRunRecords = previous })
	root := t.TempDir()
	shared := putObjects(t, root, uniqueValues("shared", 5)...)
	all := [][]fold.ObjectRef{shared}
	for session := range 7 {
		own := putObjects(t, root, uniqueValues(fmt.Sprintf("own-%d", session), 3)...)
		all = append(all, own)
		writeManifest(t, root, fmt.Sprintf("session-%d", session), append(append([]fold.ObjectRef{}, own...), shared...))
	}
	directory := t.TempDir()
	index, err := buildReferenceIndex(context.Background(), root, directory)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	if runs, _ := filepath.Glob(filepath.Join(directory, "run-*")); len(runs) < 2 {
		t.Fatalf("the test sorted only %d run(s) on disk", len(runs))
	}
	// Two passes: a build reads the list more than once.
	for range 2 {
		var got []string
		var bytesSeen int64
		rows := index.rows(context.Background())
		for rows.Next() {
			got = append(got, rows.Ref().SHA256)
			bytesSeen += rows.Ref().RawBytes
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, digestsOf(all...)) || index.count != int64(len(got)) || index.rawBytes != bytesSeen {
			t.Fatalf("listed %d objects (count %d, %d of %d bytes), want %d", len(got), index.count, bytesSeen, index.rawBytes, len(digestsOf(all...)))
		}
	}
}

func TestReferenceIndexRefusesOneDigestWithTwoLengths(t *testing.T) {
	sorter := &referenceSorter{directory: t.TempDir()}
	digest := digestBytes([]byte("object"))
	for _, size := range []int64{6, 7} {
		if err := sorter.add(fold.ObjectRef{SHA256: digest, RawBytes: size}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sorter.merge(context.Background(), &referenceIndex{}); err == nil || !strings.Contains(err.Error(), "conflicting raw lengths") {
		t.Fatalf("merge = %v", err)
	}
}

// A build needs room for the metadata it writes, not for an uncompressed copy
// of every manifest that the previous archive already holds.
func TestMetadataEstimateFollowsThePreviousArchive(t *testing.T) {
	root := t.TempDir()
	refs := putObjects(t, root, uniqueValues("value", 200)...)
	for session := range 20 {
		writeManifest(t, root, fmt.Sprintf("session-%d", session), refs)
	}
	buildIncremental(t, root)
	estimate := func(previous *Resolver) int64 {
		bytes, err := estimateGenerationMetadata(context.Background(), root, previous, 200, 200*2000, defaultBlockBytes, 0)
		if err != nil {
			t.Fatal(err)
		}
		return bytes
	}
	resolver, err := Open(root, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer resolver.Close()
	old := time.Now().Add(-48 * time.Hour)
	for session := range 20 {
		if err := os.Chtimes(fold.ManifestPath(root, fmt.Sprintf("session-%d", session)), old, old); err != nil {
			t.Fatal(err)
		}
	}
	carried, fresh := estimate(resolver), estimate(nil)
	if carried >= fresh {
		t.Fatalf("metadata priced at %d with an archive and %d without", carried, fresh)
	}
	archive, err := os.Stat(filepath.Join(filepath.Dir(currentPacks(t, root)[0]), recoveryArchiveFilename))
	if err != nil {
		t.Fatal(err)
	}
	if carried < 64<<20+archive.Size() {
		t.Fatalf("metadata priced at %d, below the %d-byte archive it has to write", carried, archive.Size())
	}
}

// twoGenerations returns a store without loose objects whose older generation
// shares no pack file with the current one.
func twoGenerations(t *testing.T) (string, BuildResult) {
	t.Helper()
	root := t.TempDir()
	writeManifest(t, root, "a", putObjects(t, root, uniqueValues("a", 4)...))
	writeManifest(t, root, "b", putObjects(t, root, uniqueValues("b", 4)...))
	older, err := Build(context.Background(), root, BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Build(context.Background(), root, BuildOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := RetireLoose(context.Background(), root, RetireLooseOptions{Apply: true}); err != nil {
		t.Fatal(err)
	}
	return root, older
}

func requireOlderGenerationKept(t *testing.T, root string, older BuildResult) {
	t.Helper()
	path := filepath.Join(root, "packs", older.Generation)
	ctx := WithKnownDigests(context.Background(), root)
	_, err := storage.Collect(ctx, storage.GCOptions{
		StoreDir: root, Apply: true, KeepPackGenerations: 1, AuthorizePackGenerationRemoval: NewGenerationRemovalAuthorizer(root),
	})
	if err == nil {
		t.Fatal("collection accepted a damaged current generation")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the last complete generation is gone: %v", err)
	}
}

func TestAPackDamagedWhileItIsCheckedIsNotRecorded(t *testing.T) {
	root, older := twoGenerations(t)
	path := currentPacks(t, root)[0]
	// Only this file has to be checked again; the manifests stay proven. Its
	// objects are read back fine, then the bytes change under the same size and
	// times, so only the recorded digest can tell.
	touched := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, touched, touched); err != nil {
		t.Fatal(err)
	}
	packSettling = func(string) { packSettling = nil; decay(t, path) }
	t.Cleanup(func() { packSettling = nil })
	for range 2 {
		if report, err := ProveCurrent(context.Background(), root); err != nil || report.IssueCount == 0 {
			t.Fatalf("a damaged pack passed: %+v, %v", report, err)
		}
	}
	requireOlderGenerationKept(t, root, older)
}

func TestAReplacedIndexVoidsEveryProof(t *testing.T) {
	root, older := twoGenerations(t)
	directory := filepath.Dir(currentPacks(t, root)[0])
	index, err := openIndexV3(directory)
	if err != nil {
		t.Fatal(err)
	}
	meta := index.meta
	last, err := index.readObjectRecord(meta.ObjectCount - 1)
	if err := errors.Join(err, index.close()); err != nil {
		t.Fatal(err)
	}
	// A well-formed index that lacks one object.
	meta.ObjectCount--
	meta.BlockCount = last.FirstBlock
	if err := errors.Join(
		os.Truncate(filepath.Join(directory, indexV3ObjectsFile), meta.ObjectCount*objectV3RecordBytes),
		os.Truncate(filepath.Join(directory, indexV3BlocksFile), meta.BlockCount*blockV3RecordBytes),
		os.Remove(filepath.Join(directory, indexV3MetaFilename)),
		writeIndexV3Meta(directory, meta),
	); err != nil {
		t.Fatal(err)
	}
	if proof := loadGenerationProof(root, filepath.Base(directory)); len(proof.Packs) != 0 || len(proof.Manifests) != 0 {
		t.Fatalf("%d packs and %d manifests stayed proven under another index", len(proof.Packs), len(proof.Manifests))
	}
	if report, err := ProveCurrent(context.Background(), root); err != nil || report.IssueCount == 0 {
		t.Fatalf("an index without one object passed: %+v, %v", report, err)
	}
	requireOlderGenerationKept(t, root, older)
}

// stoppedAfter reports cancellation once its file checks have begun.
type stoppedAfter struct {
	context.Context
	stopped func() bool
}

func (c stoppedAfter) Err() error {
	if c.stopped() {
		return context.Canceled
	}
	return nil
}

func TestAStoppedRereadKeepsTheDamageItFound(t *testing.T) {
	root := t.TempDir()
	writeManifest(t, root, "a", putObjects(t, root, uniqueValues("a", 4)...))
	buildIncremental(t, root)
	if _, err := RetireLoose(context.Background(), root, RetireLooseOptions{Apply: true}); err != nil {
		t.Fatal(err)
	}
	writeManifest(t, root, "b", putObjects(t, root, uniqueValues("b", 4)...))
	buildIncremental(t, root)
	packs := currentPacks(t, root)
	if len(packs) != 2 {
		t.Fatalf("packs = %v", packs)
	}
	generation, err := CurrentGeneration(root)
	if err != nil {
		t.Fatal(err)
	}
	proof := loadGenerationProof(root, generation)
	for index, path := range packs {
		file := proof.Packs[filepath.Base(path)]
		file.VerifiedAt = int64(index + 1)
		proof.Packs[filepath.Base(path)] = file
	}
	proof.save(root)
	decay(t, packs[0])
	// Stop during the second file: the first one, already found damaged,
	// takes a known number of checks.
	for allowed := 1; ; allowed++ {
		if allowed > 100 {
			t.Fatal("the reread never got past the first file")
		}
		left := allowed
		ctx := stoppedAfter{context.Background(), func() bool { left--; return left < 0 }}
		proof.save(root)
		_, err := ScrubProven(ctx, root, time.Hour, 1<<30)
		if err == nil {
			t.Fatal("a damaged file passed")
		}
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "changed pack file") {
			continue
		}
		break
	}
	if report, err := ProveCurrent(context.Background(), root); err != nil || report.IssueCount == 0 {
		t.Fatalf("the damage was forgotten: %+v, %v", report, err)
	}
}

func TestAKilledCollectionIsFinishedOrUndone(t *testing.T) {
	root, older := twoGenerations(t)
	packs := filepath.Join(root, "packs")
	checking := filepath.Join(packs, ".gc-staging", "token-1")
	removing := filepath.Join(packs, ".gc-staging", "token-2", ".removing")
	if err := errors.Join(
		os.MkdirAll(checking, 0o700), os.MkdirAll(removing, 0o700),
		os.Rename(filepath.Join(packs, older.Generation), filepath.Join(checking, older.Generation)),
		os.WriteFile(filepath.Join(removing, "pack-000001.pack"), []byte("half removed"), 0o600),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveAbandonedBuilds(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(packs, older.Generation, publishedMarkerFilename)); err != nil {
		t.Fatalf("a generation that was only being checked was not put back: %v", err)
	}
	if _, err := os.Stat(filepath.Join(packs, ".gc-staging")); !os.IsNotExist(err) {
		t.Fatalf("staging is still there: %v", err)
	}
}
