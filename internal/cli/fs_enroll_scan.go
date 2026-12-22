package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/samekind/codexfold/internal/codex"
	"github.com/samekind/codexfold/internal/mountfs"
	"github.com/samekind/codexfold/internal/nativezst"
	"github.com/samekind/codexfold/internal/nsroots"
)

// enrollmentCandidate is one native rollout file eligible for folding.
type enrollmentCandidate struct {
	Route    string
	Native   string
	Identity mountfs.NativeIdentity
}

// scanEnrollmentCandidates walks the native tree instead of Codex's thread
// index. Every file is its own candidate: originals, continuation rollouts,
// forks and subagent rollouts alike. A candidate's key combines its route and
// file object, so a replaced file starts its stability observation afresh.
// The returned sessions are what the planner consumes: RolloutPath is the
// Codex-visible path, so writer probes see Codex's handles through the mount.
func scanEnrollmentCandidates(home, nativeRoot, store string) ([]codex.Session, map[string]enrollmentCandidate, error) {
	if restoreAllInProgress(store) {
		// Everything is being turned back into ordinary files.
		return nil, map[string]enrollmentCandidate{}, nil
	}
	excluded, err := mountfs.EnrollmentExcludedRoutes(store)
	if err != nil {
		return nil, nil, err
	}
	sessions := make([]codex.Session, 0)
	candidates := make(map[string]enrollmentCandidate)
	for _, top := range nsroots.All() {
		root := filepath.Join(nativeRoot, top.Name)
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if errors.Is(walkErr, os.ErrNotExist) {
					return nil
				}
				return walkErr
			}
			name := entry.Name()
			if entry.IsDir() {
				if strings.HasPrefix(name, ".") && path != root {
					return filepath.SkipDir
				}
				return nil
			}
			if !entry.Type().IsRegular() || strings.HasPrefix(name, ".") {
				return nil
			}
			relative, err := filepath.Rel(nativeRoot, path)
			if err != nil {
				return nil
			}
			route := "/" + filepath.ToSlash(relative)
			if excluded[route] {
				return nil
			}
			info, err := entry.Info()
			if err != nil || info.Size() == 0 {
				return nil
			}
			// Compressed bytes have nothing to share. The .zst folder stores
			// what is inside them instead.
			if nativezst.IsCompressed(path) {
				return nil
			}
			identity := mountfs.NativeFileIdentity(info)
			digest := sha256.Sum256([]byte(route + "\x00" + identity.Object))
			key := "candidate-" + hex.EncodeToString(digest[:16])
			candidates[key] = enrollmentCandidate{Route: route, Native: path, Identity: identity}
			sessions = append(sessions, codex.Session{
				ID:          key,
				RolloutPath: homeRolloutPath(home, route),
				UpdatedAt:   info.ModTime().Unix(),
				Archived:    top.Archived,
			})
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return sessions, candidates, nil
}
