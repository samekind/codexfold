package pack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/samekind/codexfold/internal/fold"
)

type DoctorIssue struct {
	ObjectSHA256 string `json:"object_sha256,omitempty"`
	Message      string `json:"message"`
}

type DoctorResult struct {
	Generation            string        `json:"generation,omitempty"`
	ObjectCount           int64         `json:"object_count"`
	VerifiedCount         int64         `json:"verified_count"`
	ManifestCount         int           `json:"manifest_count"`
	VerifiedManifestCount int           `json:"verified_manifest_count"`
	IssueCount            int           `json:"issue_count"`
	Issues                []DoctorIssue `json:"issues,omitempty"`
}

func Doctor(ctx context.Context, storeDir string) (DoctorResult, error) {
	resolver, err := Open(storeDir, OpenOptions{CacheBytes: -1})
	if err != nil {
		bootstrap, bootstrapErr := IsBootstrapStore(storeDir)
		if bootstrapErr != nil {
			return DoctorResult{}, bootstrapErr
		}
		if bootstrap {
			return DoctorResult{}, nil
		}
		return DoctorResult{IssueCount: 1, Issues: []DoctorIssue{{Message: err.Error()}}}, nil
	}
	defer resolver.Close()
	result := DoctorResult{Generation: resolver.Generation(), ObjectCount: resolver.ObjectCount()}
	buffer := make([]byte, 128<<10)
	for position := int64(0); position < resolver.ObjectCount(); {
		batch := make([]Object, 0, 256)
		for len(batch) < 256 && position < resolver.ObjectCount() {
			if err := ctx.Err(); err != nil {
				return DoctorResult{}, err
			}
			object, objectErr := resolver.objectAt(position)
			position++
			if objectErr != nil {
				result.Issues = append(result.Issues, DoctorIssue{Message: objectErr.Error()})
				continue
			}
			batch = append(batch, object)
		}
		// A bounded physical-order window reduces pack switches without a
		// corpus-sized object map or reordering a session's reconstruction.
		sortByPackOffset(batch)
		for _, object := range batch {
			if err := verifyObject(ctx, resolver, object, buffer); err != nil {
				if ctx.Err() != nil {
					return DoctorResult{}, ctx.Err()
				}
				result.Issues = append(result.Issues, DoctorIssue{ObjectSHA256: object.SHA256, Message: err.Error()})
				continue
			}
			result.VerifiedCount++
		}
	}
	if err := verifyPackedManifests(ctx, storeDir, resolver, &result); err != nil {
		return DoctorResult{}, err
	}
	result.IssueCount = len(result.Issues)
	return result, nil
}

// IsBootstrapStore reports whether the store has never committed fold data.
// A transparent filesystem must be able to mount native passthrough before the
// first session is folded, but partial objects or pack generations are never a
// valid substitute for a committed CURRENT generation.
func IsBootstrapStore(storeDir string) (bool, error) {
	for _, root := range []string{"manifests", "objects", "packs"} {
		entries, err := os.ReadDir(filepath.Join(filepath.Clean(storeDir), root))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if len(entries) != 0 {
			return false, nil
		}
	}
	return true, nil
}

func verifyPackedManifests(ctx context.Context, storeDir string, resolver *Resolver, result *DoctorResult) error {
	manifestRoot := filepath.Join(storeDir, "manifests")
	err := filepath.WalkDir(manifestRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		result.ManifestCount++
		manifest, err := fold.LoadManifestPath(path)
		if err != nil {
			result.Issues = append(result.Issues, DoctorIssue{Message: fmt.Sprintf("manifest %s: %v", path, err)})
			return nil
		}
		hasher := sha256.New()
		buffer := make([]byte, 1<<20)
		var manifestBytes int64
		for partIndex, part := range manifest.Parts {
			var objectOffset int64
			for objectOffset < part.Object.RawBytes {
				need := len(buffer)
				if remaining := part.Object.RawBytes - objectOffset; int64(need) > remaining {
					need = int(remaining)
				}
				n, readErr := resolver.ReadAt(ctx, part.Object, buffer[:need], objectOffset)
				if n > 0 {
					_, _ = hasher.Write(buffer[:n])
					objectOffset += int64(n)
					manifestBytes += int64(n)
				}
				if readErr != nil && !errors.Is(readErr, io.EOF) {
					result.Issues = append(result.Issues, DoctorIssue{Message: fmt.Sprintf("manifest %s part %d: %v", path, partIndex, readErr)})
					return nil
				}
				if n == 0 {
					break
				}
			}
			if objectOffset != part.Object.RawBytes {
				result.Issues = append(result.Issues, DoctorIssue{Message: fmt.Sprintf("manifest %s part %d: packed object ended at %d of %d bytes", path, partIndex, objectOffset, part.Object.RawBytes)})
				return nil
			}
		}
		if manifestBytes != manifest.Source.Bytes || hex.EncodeToString(hasher.Sum(nil)) != manifest.Source.SHA256 {
			result.Issues = append(result.Issues, DoctorIssue{Message: fmt.Sprintf("manifest %s: packed reconstruction mismatch", path)})
			return nil
		}
		result.VerifiedManifestCount++
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func verifyGeneration(ctx context.Context, directory string) error {
	resolver, err := openGeneration(directory, 0, false)
	if err != nil {
		return err
	}
	defer resolver.Close()
	buffer := make([]byte, 128<<10)
	for position := int64(0); position < resolver.ObjectCount(); position++ {
		object, err := resolver.objectAt(position)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := verifyObject(ctx, resolver, object, buffer); err != nil {
			return fmt.Errorf("packed object %s verification failed: %w", object.SHA256, err)
		}
	}
	return nil
}
