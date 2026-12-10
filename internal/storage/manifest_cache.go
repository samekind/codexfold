package storage

import (
	"os"
	"sync"
	"time"
)

// ManifestCache remembers, per manifest file, the few fields an inventory
// uses and the digest of its bytes, so a periodic scan decodes and hashes only
// the manifests that changed since the last scan instead of all of them.
// Manifests are published by renaming a complete file into place, so an
// unchanged file identity means unchanged content. A nil cache reads every
// manifest. Only read-only observers should use one: destructive callers
// prove manifests from their bytes every time.
type ManifestCache struct {
	mu      sync.Mutex
	entries map[string]manifestCacheEntry
}

type manifestCacheEntry struct {
	info     os.FileInfo
	manifest manifestRecord
	digest   string
}

func (c *ManifestCache) lookup(path string) (manifestCacheEntry, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return manifestCacheEntry{}, false
	}
	c.mu.Lock()
	cached, ok := c.entries[path]
	c.mu.Unlock()
	if !ok || !FileMetadataUnchanged(cached.info, info) {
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
	before, beforeErr := os.Lstat(path)
	readAt := time.Now()
	manifest, digest, err := decodeManifestWithDigest(path)
	if err != nil {
		return manifest, err
	}
	after, afterErr := os.Lstat(path)
	// Keep the entry only if the file did not change around the read and its
	// last change is old enough that a later change would show in its times.
	if beforeErr == nil && afterErr == nil && FileMetadataUnchanged(before, after) && MetadataSettled(readAt, after) {
		kept := manifest
		kept.Parts = nil // validated above; an inventory never reads them again
		c.mu.Lock()
		if c.entries == nil {
			c.entries = make(map[string]manifestCacheEntry)
		}
		c.entries[path] = manifestCacheEntry{info: after, manifest: kept, digest: digest}
		c.mu.Unlock()
	}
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

// retain forgets manifests that a complete scan no longer found.
func (c *ManifestCache) retain(seen map[string]struct{}) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for path := range c.entries {
		if _, ok := seen[path]; !ok {
			delete(c.entries, path)
		}
	}
}
