package storage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"
)

// ManifestCache remembers, per manifest file, the few fields an inventory
// uses and the digest of its bytes, so a scan decodes and hashes only the
// manifests that changed since the last scan instead of all of them: on one
// store 1.2 GB of JSON, several times per folded file.
// Manifests are published by renaming a complete file into place, so an
// unchanged file identity, change time included, means unchanged content. A
// nil cache reads every manifest, as doctor does. Maintenance that deletes
// data also needs the pack proof, which rebuilt each manifest's source.
type ManifestCache struct {
	mu      sync.Mutex
	entries map[string]manifestCacheEntry
	// path, when set, keeps the cache across restarts: a daemon start
	// otherwise decoded every manifest again, 1.2 GB of JSON on one machine.
	path  string
	dirty bool
}

// manifestCacheMissed is set by tests to count manifests read from disk.
var manifestCacheMissed func(string)

// manifestCacheVersion changes whenever manifestRecord or fileStamp does.
const manifestCacheVersion = 1

var (
	sharedManifestCachesMu sync.Mutex
	sharedManifestCaches   = map[string]*ManifestCache{}
)

// SharedManifestCache returns the process-wide cache for one store, for the
// read-only observers that scan it on their own schedules: the storage status
// report, the enrollment report and the shared inventory that prices
// foreground work. Each would otherwise decode every manifest itself. It is
// kept in <store>/service/cache across restarts.
func SharedManifestCache(store string) *ManifestCache {
	if absolute, err := filepath.Abs(store); err == nil {
		store = absolute
	}
	store = filepath.Clean(store)
	sharedManifestCachesMu.Lock()
	defer sharedManifestCachesMu.Unlock()
	cache := sharedManifestCaches[store]
	if cache == nil {
		cache = loadManifestCache(filepath.Join(store, "service", "cache", "manifest-cache.json"))
		sharedManifestCaches[store] = cache
	}
	return cache
}

type manifestCacheEntry struct {
	stamp    fileStamp
	manifest manifestRecord
	digest   string
}

// fileStamp holds what FileMetadataUnchanged compares, in a form that can be
// kept on disk: the file's device and inode, mode, size, and its modification
// and inode change times.
type fileStamp struct {
	Device     uint64 `json:"device"`
	Inode      uint64 `json:"inode"`
	Mode       uint32 `json:"mode"`
	Size       int64  `json:"size"`
	ModTime    int64  `json:"mod_time_ns"`
	ChangeTime int64  `json:"change_time_ns"`
}

func stampOf(info os.FileInfo) (fileStamp, bool) {
	changed, ok := fileChangeInstant(info)
	if !ok {
		return fileStamp{}, false
	}
	x := reflect.ValueOf(info.Sys())
	if x.Kind() != reflect.Pointer || x.IsNil() || x.Elem().Kind() != reflect.Struct {
		return fileStamp{}, false
	}
	device, deviceOK := unsignedField(x.Elem().FieldByName("Dev"))
	inode, inodeOK := unsignedField(x.Elem().FieldByName("Ino"))
	if !deviceOK || !inodeOK {
		return fileStamp{}, false
	}
	return fileStamp{
		Device: device, Inode: inode, Mode: uint32(info.Mode()), Size: info.Size(),
		ModTime: info.ModTime().UnixNano(), ChangeTime: changed.UnixNano(),
	}, true
}

func unsignedField(value reflect.Value) (uint64, bool) {
	switch {
	case !value.IsValid():
		return 0, false
	case value.CanUint():
		return value.Uint(), true
	case value.CanInt():
		return uint64(value.Int()), true
	}
	return 0, false
}

type persistedManifestCache struct {
	Version int                                `json:"version"`
	Entries map[string]persistedManifestRecord `json:"entries"`
}

type persistedManifestRecord struct {
	Stamp    fileStamp      `json:"stamp"`
	Manifest manifestRecord `json:"manifest"`
	Digest   string         `json:"digest"`
}

// loadManifestCache starts from the cache file when it is readable and of
// this version, and empty otherwise: a lost cache costs one full decode.
func loadManifestCache(path string) *ManifestCache {
	cache := &ManifestCache{path: path}
	data, err := os.ReadFile(path)
	if err != nil {
		return cache
	}
	var persisted persistedManifestCache
	if json.Unmarshal(data, &persisted) != nil || persisted.Version != manifestCacheVersion {
		return cache
	}
	cache.entries = make(map[string]manifestCacheEntry, len(persisted.Entries))
	for manifestPath, entry := range persisted.Entries {
		if entry.Digest == "" || entry.Manifest.Parts != nil {
			continue
		}
		cache.entries[manifestPath] = manifestCacheEntry{stamp: entry.Stamp, manifest: entry.Manifest, digest: entry.Digest}
	}
	return cache
}

func (c *ManifestCache) lookup(path string) (manifestCacheEntry, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return manifestCacheEntry{}, false
	}
	stamp, ok := stampOf(info)
	if !ok {
		return manifestCacheEntry{}, false
	}
	c.mu.Lock()
	cached, ok := c.entries[path]
	c.mu.Unlock()
	if !ok || cached.stamp != stamp {
		return manifestCacheEntry{}, false
	}
	return cached, true
}

func (c *ManifestCache) decode(path string) (manifestRecord, error) {
	if c == nil {
		return decodeManifest(path)
	}
	if cached, ok := c.lookup(path); ok {
		return cached.manifest, nil
	}
	if manifestCacheMissed != nil {
		manifestCacheMissed(path)
	}
	before, beforeErr := os.Lstat(path)
	readAt := time.Now()
	manifest, digest, err := decodeManifestWithDigest(path)
	if err != nil {
		return manifest, err
	}
	after, afterErr := os.Lstat(path)
	// Keep the entry only if the file did not change around the read and its
	// last change is old enough that a later change would show in its times.
	if beforeErr != nil || afterErr != nil || !FileMetadataUnchanged(before, after) || !MetadataSettled(readAt, after) {
		return manifest, nil
	}
	stamp, ok := stampOf(after)
	if !ok {
		return manifest, nil
	}
	kept := manifest
	kept.Parts = nil // validated above; an inventory never reads them again
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]manifestCacheEntry)
	}
	c.entries[path] = manifestCacheEntry{stamp: stamp, manifest: kept, digest: digest}
	c.dirty = true
	c.mu.Unlock()
	return manifest, nil
}

// validate checks a managed session against its current manifest, from the
// cache when the manifest file is unchanged and from its bytes otherwise.
func (c *ManifestCache) validate(reference ManagedSessionReference) error {
	if c == nil {
		return ValidateManagedSessionReference(reference)
	}
	if err := checkManagedSessionReference(reference); err != nil {
		return err
	}
	if cached, ok := c.lookup(reference.ManifestPath); ok {
		return matchManagedSessionManifest(reference, cached.manifest, cached.digest)
	}
	return ValidateManagedSessionReference(reference)
}

// retain forgets manifests that a complete scan no longer found, then keeps
// the cache on disk if the scan changed it.
func (c *ManifestCache) retain(seen map[string]struct{}) {
	if c == nil {
		return
	}
	c.mu.Lock()
	for path := range c.entries {
		if _, ok := seen[path]; !ok {
			delete(c.entries, path)
			c.dirty = true
		}
	}
	if c.path == "" || !c.dirty {
		c.mu.Unlock()
		return
	}
	persisted := persistedManifestCache{Version: manifestCacheVersion, Entries: make(map[string]persistedManifestRecord, len(c.entries))}
	for path, entry := range c.entries {
		persisted.Entries[path] = persistedManifestRecord{Stamp: entry.stamp, Manifest: entry.manifest, Digest: entry.digest}
	}
	c.dirty = false
	c.mu.Unlock()
	if err := writeManifestCache(c.path, persisted); err != nil {
		c.mu.Lock()
		c.dirty = true
		c.mu.Unlock()
	}
}

// writeManifestCache replaces the cache file without fsync: it is only a
// cache, and a torn or missing one is read as empty.
func writeManifestCache(path string, persisted persistedManifestCache) error {
	data, err := json.Marshal(persisted)
	if err != nil {
		return err
	}
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, ".manifest-cache-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	_, writeErr := temporary.Write(data)
	closeErr := temporary.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(temporaryPath)
		return err
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		_ = os.Remove(temporaryPath)
		return err
	}
	return nil
}
