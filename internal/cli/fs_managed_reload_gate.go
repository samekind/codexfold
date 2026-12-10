package cli

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// managedReloadSafetyInterval bounds how long the periodic managed reload
	// trusts an unchanged store fingerprint before it runs a full pass anyway.
	managedReloadSafetyInterval = 5 * time.Minute
	// managedReloadStampMargin is how old the newest change in a fingerprint
	// must be before the fingerprint is trusted. A change made inside the
	// file system's timestamp granularity, right after the fingerprint was
	// taken, could otherwise leave every directory time unchanged.
	managedReloadStampMargin = 2 * time.Second
)

// managedReloadStampDirectories are the store paths a managed reload reads
// besides the session directories. Every file in them is published by
// renaming a complete file into place, and every removal unlinks an entry,
// so either changes the directory's modification time.
var managedReloadStampDirectories = []string{
	"fs",
	filepath.Join("fs", "sessions"),
	filepath.Join("fs", "deletions"),
	filepath.Join("fs", "deleted"),
	filepath.Join("fs", "deletion-purges"),
	filepath.Join("fs", "retired"),
	filepath.Join("fs", "native-retirements"),
	"manifests",
	"packs",
}

// managedReloadFingerprint summarizes everything a managed reload reads from
// the store, without reading a file: the modification times of the store
// directories above and of every session's metadata directory, plus the
// in-memory namespace version, which changes when a file is created, renamed
// or removed through the mount or in the native tree.
type managedReloadFingerprint struct {
	digest  [32]byte
	newest  time.Time
	version uint64
}

func managedReloadFingerprintOf(store string, namespaceVersion uint64) (managedReloadFingerprint, error) {
	hasher := sha256.New()
	var newest time.Time
	var buffer [8]byte
	add := func(path string) error {
		info, err := os.Lstat(path)
		_, _ = hasher.Write([]byte(path))
		_, _ = hasher.Write([]byte{0})
		if errors.Is(err, os.ErrNotExist) {
			_, _ = hasher.Write([]byte("missing\n"))
			return nil
		}
		if err != nil {
			return err
		}
		modified := info.ModTime()
		if modified.After(newest) {
			newest = modified
		}
		binary.LittleEndian.PutUint64(buffer[:], uint64(modified.UnixNano()))
		_, _ = hasher.Write(buffer[:])
		binary.LittleEndian.PutUint64(buffer[:], uint64(info.Size()))
		_, _ = hasher.Write(buffer[:])
		binary.LittleEndian.PutUint64(buffer[:], uint64(info.Mode()))
		_, _ = hasher.Write(buffer[:])
		return nil
	}
	for _, directory := range managedReloadStampDirectories {
		if err := add(filepath.Join(store, directory)); err != nil {
			return managedReloadFingerprint{}, err
		}
	}
	sessions := filepath.Join(store, "fs", "sessions")
	entries, err := os.ReadDir(sessions)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return managedReloadFingerprint{}, err
	}
	for _, entry := range entries {
		// Only a session directory's own time shows a publication inside it;
		// any other entry coming or going already changes fs/sessions.
		if !entry.IsDir() {
			continue
		}
		if err := add(filepath.Join(sessions, entry.Name())); err != nil {
			return managedReloadFingerprint{}, err
		}
	}
	var fingerprint managedReloadFingerprint
	copy(fingerprint.digest[:], hasher.Sum(nil))
	fingerprint.newest = newest
	fingerprint.version = namespaceVersion
	return fingerprint, nil
}

// managedReloadGate lets the periodic managed reload skip its full pass, which
// decodes every session's state and checkpoint, when nothing that pass reads
// has changed since the last pass that left nothing pending. A pass that
// reported a problem, left work pending or wanted another round is never
// skipped after, and neither is any pass once the safety interval has passed.
type managedReloadGate struct {
	mu       sync.Mutex
	safety   time.Duration
	now      func() time.Time
	recorded managedReloadFingerprint
	settled  bool
	lastFull time.Time
}

func newManagedReloadGate(safety time.Duration) *managedReloadGate {
	return &managedReloadGate{safety: safety, now: time.Now}
}

// skip reports whether a periodic pass can be left out: the last full pass was
// settled, the safety interval has not passed and the store is unchanged.
func (g *managedReloadGate) skip(current managedReloadFingerprint) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.settled || g.now().Sub(g.lastFull) >= g.safety {
		return false
	}
	return current.digest == g.recorded.digest && current.version == g.recorded.version
}

// finish records a full pass. start is the fingerprint taken before the pass
// read anything, so a change made during the pass shows up as a difference at
// the next tick.
func (g *managedReloadGate) finish(start managedReloadFingerprint, startedAt time.Time, settled bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastFull = startedAt
	g.recorded = start
	g.settled = settled && start.newest.Before(startedAt.Add(-managedReloadStampMargin))
}

// invalidate makes the next pass a full one.
func (g *managedReloadGate) invalidate() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.settled = false
}
