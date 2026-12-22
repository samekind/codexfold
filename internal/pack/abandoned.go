package pack

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/samekind/codexfold/internal/storage"
)

// RemoveAbandonedBuilds deletes what pack builds that never finished left
// behind: staging generations (packs/.generation-*) and reference indexes
// (.pack-references-*). A build is killed with its process when the machine
// restarts or the daemon is replaced, so its deferred cleanup never runs. The
// same goes for a collection that was killed while it removed a generation.
//
// Build takes the objects lock before it creates either directory and holds it
// until it has published or removed them; the lock is released when its
// process exits. Holding the lock therefore proves no build owns them. If the
// lock is held, nothing is removed and ErrOperationLockHeld is returned.
func RemoveAbandonedBuilds(storeDir string) ([]string, error) {
	if storeDir == "" {
		return nil, errors.New("pack store directory is required")
	}
	lock, err := storage.AcquireOperationLock(storeDir, "objects")
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	var removed []string
	for _, location := range []struct{ directory, prefix string }{
		{filepath.Join(storeDir, "packs"), ".generation-"},
		{storeDir, ".pack-references-"},
	} {
		entries, err := os.ReadDir(location.directory)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, err
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), location.prefix) || !entry.IsDir() {
				continue
			}
			path := filepath.Join(location.directory, entry.Name())
			if err := os.RemoveAll(path); err != nil {
				return removed, err
			}
			removed = append(removed, path)
		}
	}
	return removed, storage.RecoverStagedPackGenerations(storeDir)
}
