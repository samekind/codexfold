package mountfs

// Versions up to v0.4.0-beta.3 held appends to unfolded files in memory and
// committed them through a journal. Writes now go straight to the file, so
// this only settles a journal such a version left behind when it was killed.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/samekind/codexfold/internal/dirsync"
)

const nativeAppendJournalVersion = 1

type nativeAppendJournal struct {
	Version    int    `json:"version"`
	TargetPath string `json:"target_path"`
	BaseSize   int64  `json:"base_size"`
	FinalSize  int64  `json:"final_size"`
	TailSHA256 string `json:"tail_sha256"`
}

func recoverNativeAppendTransactions(nativeRoot string, journalRoot string) error {
	entries, err := os.ReadDir(journalRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return fmt.Errorf("native append journal contains an unexpected directory %q", entry.Name())
		}
		path := filepath.Join(journalRoot, entry.Name())
		if strings.HasPrefix(entry.Name(), ".native-append-") && strings.HasSuffix(entry.Name(), ".tmp") {
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		if !strings.HasSuffix(entry.Name(), ".json") {
			return fmt.Errorf("native append journal contains an unexpected file %q", entry.Name())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var record nativeAppendJournal
		if err := json.Unmarshal(data, &record); err != nil {
			return fmt.Errorf("decode native append journal %s: %w", entry.Name(), err)
		}
		if err := validateNativeAppendJournal(nativeRoot, record); err != nil {
			return fmt.Errorf("validate native append journal %s: %w", entry.Name(), err)
		}
		info, err := os.Stat(record.TargetPath)
		if err != nil {
			return err
		}
		committed := false
		if info.Size() == record.FinalSize {
			digest, hashErr := hashNativeAppendTail(record.TargetPath, record.BaseSize, record.FinalSize-record.BaseSize)
			committed = hashErr == nil && digest == record.TailSHA256
		}
		if !committed {
			if info.Size() < record.BaseSize {
				return fmt.Errorf("native append target is shorter than its rollback size: %s", record.TargetPath)
			}
			if err := os.Truncate(record.TargetPath, record.BaseSize); err != nil {
				return err
			}
			if err := syncNativePath(record.TargetPath); err != nil {
				return err
			}
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return syncDirectory(journalRoot)
}

func validateNativeAppendJournal(nativeRoot string, record nativeAppendJournal) error {
	if record.Version != nativeAppendJournalVersion || record.BaseSize < 0 || record.FinalSize < record.BaseSize {
		return errors.New("native append journal metadata is invalid")
	}
	target := filepath.Clean(record.TargetPath)
	relative, err := filepath.Rel(filepath.Clean(nativeRoot), target)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("native append journal target is outside the native root")
	}
	digest, err := hex.DecodeString(record.TailSHA256)
	if err != nil || len(digest) != sha256.Size {
		return errors.New("native append journal digest is invalid")
	}
	return nil
}

func hashNativeAppendTail(path string, offset int64, size int64) (string, error) {
	if offset < 0 || size < 0 {
		return "", errors.New("invalid native append hash range")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.CopyN(hasher, io.NewSectionReader(file, offset, size), size); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func syncNativePath(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	return errors.Join(syncErr, closeErr)
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := dirsync.Sync(directory)
	closeErr := directory.Close()
	return errors.Join(syncErr, closeErr)
}
