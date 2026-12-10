package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestManifestCacheReusesOnlyUnchangedManifests(t *testing.T) {
	setMetadataSettleWindow(t, 0)
	root := t.TempDir()
	store := filepath.Join(root, "store")
	nativeArchived := writeSizedFile(t, filepath.Join(root, "native", "archived.jsonl"), 50)
	archived := writeJSONFile(t, filepath.Join(store, "manifests", "archived.json"), manifestFixture("archived", nativeArchived, 50))
	managed := writeJSONFile(t, filepath.Join(store, "manifests", "managed.json"), manifestFixture("managed", filepath.Join(root, "mount", "managed.jsonl"), 20))
	session := filepath.Join(store, "fs", "sessions", "managed")
	delta := writeSizedFile(t, filepath.Join(session, "delta.jsonl"), 3)
	writeJSONFile(t, filepath.Join(session, "state.json"), stateFixture(t, "managed", managed, 20, delta, "", ""))

	cache := &ManifestCache{}
	scan := func() Inventory {
		t.Helper()
		inventory, err := Scan(context.Background(), Options{StoreDir: store, ManifestCache: cache})
		if err != nil {
			t.Fatal(err)
		}
		uncached, err := Scan(context.Background(), Options{StoreDir: store})
		if err != nil {
			t.Fatal(err)
		}
		if inventory.LogicalSessionBytes != uncached.LogicalSessionBytes || inventory.NativeSources != uncached.NativeSources {
			t.Fatalf("cached scan %+v differs from uncached %+v", inventory, uncached)
		}
		return inventory
	}
	if got := scan().LogicalSessionBytes; got != 73 {
		t.Fatalf("logical bytes = %d, want 73", got)
	}
	if len(cache.entries) != 2 || cache.entries[archived].manifest.Parts != nil || cache.entries[managed].digest == "" {
		t.Fatalf("cache did not keep the two manifests without their parts: %#v", cache.entries)
	}

	// A republished manifest is read again.
	replacement := writeJSONFile(t, filepath.Join(store, "manifests", ".archived.tmp"), manifestFixture("archived", nativeArchived, 70))
	if err := os.Rename(replacement, archived); err != nil {
		t.Fatal(err)
	}
	if got := scan().LogicalSessionBytes; got != 93 {
		t.Fatalf("logical bytes after a republished manifest = %d, want 93", got)
	}

	// A managed session's manifest is still checked against its state: a
	// manifest that no longer matches is reported even though it was cached.
	writeJSONFile(t, filepath.Join(store, "manifests", ".managed.tmp"), manifestFixture("managed", filepath.Join(root, "mount", "managed.jsonl"), 21))
	if err := os.Rename(filepath.Join(store, "manifests", ".managed.tmp"), managed); err != nil {
		t.Fatal(err)
	}
	if _, err := Scan(context.Background(), Options{StoreDir: store, ManifestCache: cache}); err == nil {
		t.Fatal("a managed manifest that no longer matches its state was accepted")
	}

	// A removed manifest is forgotten.
	if err := os.Remove(archived); err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(session, "state.json"), stateFixture(t, "managed", managed, 21, delta, "", ""))
	if _, err := Scan(context.Background(), Options{StoreDir: store, ManifestCache: cache}); err != nil {
		t.Fatal(err)
	}
	if _, kept := cache.entries[archived]; kept || len(cache.entries) != 1 {
		t.Fatalf("removed manifest stayed cached: %#v", cache.entries)
	}

	// The cached manifest is still compared with the current state.
	writeJSONFile(t, filepath.Join(session, "state.json"), stateFixture(t, "managed", managed, 22, delta, "", ""))
	if _, err := Scan(context.Background(), Options{StoreDir: store, ManifestCache: cache}); err == nil {
		t.Fatal("a state that no longer matches its cached manifest was accepted")
	}
	if _, cached := cache.entries[managed]; !cached {
		t.Fatal("the check above did not use the cached manifest")
	}
}

func TestManifestCacheDoesNotKeepAManifestInsideTheSettleWindow(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "store")
	writeJSONFile(t, filepath.Join(store, "manifests", "fresh.json"), manifestFixture("fresh", filepath.Join(root, "native.jsonl"), 5))
	cache := &ManifestCache{}
	if _, err := Scan(context.Background(), Options{StoreDir: store, ManifestCache: cache}); err != nil {
		t.Fatal(err)
	}
	if len(cache.entries) != 0 {
		t.Fatalf("a manifest written just now was cached: %#v", cache.entries)
	}
}
