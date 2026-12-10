package pack

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func indexV3Fixture(t *testing.T, count int) (*indexV3, []string) {
	t.Helper()
	root := t.TempDir()
	values := make([][]byte, 0, count)
	for index := 0; index < count; index++ {
		// Some objects span several blocks.
		values = append(values, []byte(strings.Repeat(fmt.Sprintf("cached-v3-object-%06d ", index), 1+index%400)))
	}
	refs := putObjects(t, root, values...)
	writeManifest(t, root, "session", refs)
	result, err := Build(context.Background(), root, BuildOptions{BlockBytes: 4 << 10})
	if err != nil {
		t.Fatal(err)
	}
	index, err := openIndexV3(filepath.Join(root, "packs", result.Generation))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.close() })
	digests := make([]string, 0, len(refs))
	for _, ref := range refs {
		digests = append(digests, ref.SHA256)
	}
	return index, digests
}

func indexV3PackSizes(t *testing.T, index *indexV3) map[string]int64 {
	t.Helper()
	sizes := make(map[string]int64)
	for _, name := range index.meta.Packs {
		info, err := os.Stat(filepath.Join(index.directory, name))
		if err != nil {
			t.Fatal(err)
		}
		sizes[name] = info.Size()
	}
	return sizes
}

func TestIndexV3SampledLookupFindsWhatTheFullSearchFinds(t *testing.T) {
	index, digests := indexV3Fixture(t, 300)
	want := make(map[string]Object)
	multiBlock := false
	for position := int64(0); position < index.meta.ObjectCount; position++ {
		object, err := index.objectAt(position)
		if err != nil {
			t.Fatal(err)
		}
		want[object.SHA256] = object
		multiBlock = multiBlock || len(object.Blocks) > 1
	}
	if !multiBlock || len(want) != len(digests) {
		t.Fatalf("fixture: multiBlock=%t objects=%d digests=%d", multiBlock, len(want), len(digests))
	}
	missing := []string{strings.Repeat("0", 64), strings.Repeat("f", 64)}
	for digest := range want {
		// Just below and just above each digest, which falls between samples
		// and next to sample boundaries.
		for _, last := range []byte{'0', 'f'} {
			if candidate := digest[:63] + string(last); want[candidate].SHA256 == "" {
				missing = append(missing, candidate)
			}
		}
	}
	check := func(label string) {
		for digest, object := range want {
			got, found, err := index.lookup(digest)
			if err != nil || !found || !reflect.DeepEqual(got, object) {
				t.Fatalf("%s lookup %s: found=%t %v", label, digest, found, err)
			}
		}
		for _, digest := range missing {
			if _, found, err := index.lookup(digest); err != nil || found {
				t.Fatalf("%s lookup of absent %s: found=%t %v", label, digest, found, err)
			}
		}
	}
	check("binary search")
	if err := index.validate(indexV3PackSizes(t, index)); err != nil {
		t.Fatal(err)
	}
	if len(index.samples) != int((index.meta.ObjectCount+indexV3SampleStride-1)/indexV3SampleStride) {
		t.Fatalf("samples=%d for %d objects", len(index.samples), index.meta.ObjectCount)
	}
	check("sampled")
}

func TestIndexV3ValidationRejectsWhatExpansionRejects(t *testing.T) {
	index, _ := indexV3Fixture(t, 20)
	sizes := indexV3PackSizes(t, index)
	if err := index.validate(sizes); err != nil {
		t.Fatal(err)
	}
	shrunk := make(map[string]int64)
	for name := range sizes {
		shrunk[name] = 1
	}
	if err := index.validate(shrunk); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("a block outside its pack passed validation: %v", err)
	}
	if err := index.validate(map[string]int64{}); err == nil || !strings.Contains(err.Error(), "unopened pack") {
		t.Fatalf("a block in an unopened pack passed validation: %v", err)
	}
}

func TestIndexV3CachedLookupStopsReadingTheIndex(t *testing.T) {
	index, digests := indexV3Fixture(t, 300)
	for _, digest := range digests {
		want, _, _ := index.lookup(digest)
		got, found, err := index.lookupCached(digest)
		if err != nil || !found || !reflect.DeepEqual(got, want) {
			t.Fatalf("cached lookup %s differs: found=%t %v", digest, found, err)
		}
	}
	objects, blocks := index.objects, index.blocks
	closed, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	index.objects, index.blocks = closed, closed
	for pass := 0; pass < 2; pass++ {
		for _, digest := range digests {
			if _, found, err := index.lookupCached(digest); err != nil || !found {
				t.Fatalf("pass %d: cached object %s read the index again: found=%t %v", pass, digest, found, err)
			}
		}
	}
	index.objects, index.blocks = objects, blocks
}

func TestIndexV3LookupCacheIsABoundedLRU(t *testing.T) {
	index := &indexV3{}
	key := func(value int) [32]byte {
		var digest [32]byte
		copy(digest[:], fmt.Sprintf("%032d", value))
		return digest
	}
	for value := 0; value < indexV3CachedObjects; value++ {
		index.rememberLocked(key(value), Object{})
	}
	// Touch the oldest entry, then overflow by one: the next oldest goes.
	index.rememberLocked(key(0), Object{})
	index.rememberLocked(key(indexV3CachedObjects), Object{})
	if len(index.cached) != indexV3CachedObjects || index.order.Len() != indexV3CachedObjects {
		t.Fatalf("cache holds %d/%d entries", len(index.cached), index.order.Len())
	}
	if _, ok := index.cached[key(0)]; !ok {
		t.Fatal("a recently used entry was evicted")
	}
	if _, ok := index.cached[key(1)]; ok {
		t.Fatal("the least recently used entry was kept")
	}
}
