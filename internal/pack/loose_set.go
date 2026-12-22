package pack

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// looseObjects lists the loose objects of a store by digest with one walk of
// objects/. A build asks "is this object loose?" for every object it carries,
// and nearly all are only in the pack: one lookup per object on disk cost
// millions of file checks per build. The caller holds the objects lock, so
// none of them disappears; one written meanwhile is simply not in the list.
func looseObjects(storeDir string) (map[string]int64, error) {
	loose := make(map[string]int64)
	err := filepath.WalkDir(filepath.Join(storeDir, "objects"), func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		digest, ok := strings.CutSuffix(entry.Name(), ".zst")
		if !ok || entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		loose[digest] = info.Size()
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return loose, err
}
