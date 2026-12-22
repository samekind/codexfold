package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/samekind/codexfold/internal/codex"
	"github.com/samekind/codexfold/internal/codexzstd"
	"github.com/samekind/codexfold/internal/enroll"
	"github.com/samekind/codexfold/internal/mountfs"
	"github.com/samekind/codexfold/internal/nativezst"
	"github.com/samekind/codexfold/internal/pack"
	"github.com/samekind/codexfold/internal/storage"
	"github.com/spf13/cobra"
)

// storeMaintenanceMu serializes the service enrollment cycle with folding of
// Codex .zst files: a manifest that appears between the cycle's pack build
// and its loose retirement would fail the pack-only proof.
var storeMaintenanceMu sync.Mutex

const (
	nativeZstPassInterval = 30 * time.Second
	nativeZstPassBudget   = 2 * time.Minute
	// Codex renames a finished .zst into place; leave it alone for a while
	// after its last metadata change.
	nativeZstSettle       = 10 * time.Minute
	nativeZstMinimumBytes = 16 << 10
	nativeZstSweepEvery   = 10 * time.Minute
	// A file that did not fold is left alone until it changes, across
	// restarts too, and tried again after this long.
	nativeZstSkipRetry = 7 * 24 * time.Hour
	nativeZstSkipFile  = "skipped.json"
)

type nativeZstFolder struct {
	filesystem  *mountfs.Filesystem
	source      *nativezst.Source
	store       string
	diagnostics io.Writer
	refresh     func()
	skipped     map[string]nativeZstSkip
	skipDirty   bool
	lastSweep   time.Time
	lastError   string
}

type nativeZstIdentity struct {
	size    int64
	modTime int64
}

func nativeZstIdentityOf(info os.FileInfo) nativeZstIdentity {
	return nativeZstIdentity{size: info.Size(), modTime: info.ModTime().UnixNano()}
}

// nativeZstSkip is a file a pass left alone as it was then: one that will
// not fold (Codex wrote it with another encoder, or folding would not save
// space) or whose blocks are as released as they get. Without it every
// daemon start decoded and chunked all of them again: on one machine 1,445
// files, several minutes of CPU after each start.
type nativeZstSkip struct {
	identity nativeZstIdentity
	at       time.Time
}

type persistedNativeZstSkips struct {
	Version int                               `json:"version"`
	Files   map[string]persistedNativeZstSkip `json:"files"`
}

type persistedNativeZstSkip struct {
	Size      int64 `json:"size"`
	ModTimeNs int64 `json:"mod_time_ns"`
	SkippedAt int64 `json:"skipped_at"`
}

func (z *nativeZstFolder) skip(path string, identity nativeZstIdentity) {
	z.skipped[path] = nativeZstSkip{identity: identity, at: time.Now()}
	z.skipDirty = true
}

func (z *nativeZstFolder) skips(path string, identity nativeZstIdentity) bool {
	skipped, ok := z.skipped[path]
	if !ok {
		return false
	}
	if skipped.identity != identity || time.Since(skipped.at) >= nativeZstSkipRetry {
		delete(z.skipped, path)
		z.skipDirty = true
		return false
	}
	return true
}

func loadNativeZstSkips(store string) map[string]nativeZstSkip {
	skipped := make(map[string]nativeZstSkip)
	data, err := os.ReadFile(filepath.Join(nativezst.StateRoot(store), nativeZstSkipFile))
	if err != nil {
		return skipped
	}
	var persisted persistedNativeZstSkips
	if json.Unmarshal(data, &persisted) != nil || persisted.Version != 1 {
		return skipped
	}
	for path, entry := range persisted.Files {
		skipped[path] = nativeZstSkip{
			identity: nativeZstIdentity{size: entry.Size, modTime: entry.ModTimeNs},
			at:       time.Unix(entry.SkippedAt, 0),
		}
	}
	return skipped
}

// saveSkips keeps only files the scan still saw. It is a cache: losing it
// costs one more try of each file, so it is replaced without fsync.
func (z *nativeZstFolder) saveSkips(seen map[string]struct{}) error {
	for path := range z.skipped {
		if _, ok := seen[path]; !ok {
			delete(z.skipped, path)
			z.skipDirty = true
		}
	}
	if !z.skipDirty {
		return nil
	}
	persisted := persistedNativeZstSkips{Version: 1, Files: make(map[string]persistedNativeZstSkip, len(z.skipped))}
	for path, skipped := range z.skipped {
		persisted.Files[path] = persistedNativeZstSkip{Size: skipped.identity.size, ModTimeNs: skipped.identity.modTime, SkippedAt: skipped.at.Unix()}
	}
	data, err := json.Marshal(persisted)
	if err != nil {
		return err
	}
	directory := nativezst.StateRoot(z.store)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, ".skipped-*.tmp")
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
	if err := os.Rename(temporaryPath, filepath.Join(directory, nativeZstSkipFile)); err != nil {
		_ = os.Remove(temporaryPath)
		return err
	}
	z.skipDirty = false
	return nil
}

func startNativeZstFolding(ctx context.Context, filesystem *mountfs.Filesystem, source *nativezst.Source, store string, enabled func() bool, refresh func(), diagnostics io.Writer) <-chan struct{} {
	done := make(chan struct{})
	folder := &nativeZstFolder{
		filesystem: filesystem, source: source, store: store, diagnostics: diagnostics, refresh: refresh,
		skipped: loadNativeZstSkips(store),
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(nativeZstPassInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if !enabled() || !storeMaintenanceMu.TryLock() {
				continue
			}
			err := folder.pass(ctx)
			storeMaintenanceMu.Unlock()
			folder.report(err)
		}
	}()
	return done
}

func (z *nativeZstFolder) report(err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, storage.ErrOperationLockHeld) {
		z.lastError = ""
		return
	}
	if err.Error() != z.lastError {
		_, _ = fmt.Fprintf(z.diagnostics, "fold Codex .zst files: %v\n", err)
		z.lastError = err.Error()
	}
}

func (z *nativeZstFolder) pass(ctx context.Context) error {
	// The gate is held for the whole pass and the restore marker is checked
	// only once it is taken: restore-all waits for the gate after writing its
	// marker, so nothing it has seen restored is folded again behind it.
	gate, ok, err := nativezst.TryGate(z.store)
	if err != nil || !ok {
		return err
	}
	defer gate.Close()
	if restoreAllInProgress(z.store) {
		// Everything is being turned back into ordinary files.
		return nil
	}
	scan, err := z.filesystem.ScanNativeZst(ctx)
	if err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(scan.Folded)+len(scan.Candidates))
	for _, file := range scan.Folded {
		seen[file.Path] = struct{}{}
	}
	for _, file := range scan.Candidates {
		seen[file.Path] = struct{}{}
	}
	defer func() {
		if err := z.saveSkips(seen); err != nil {
			_, _ = fmt.Fprintf(z.diagnostics, "remember Codex .zst files that did not fold: %v\n", err)
		}
	}()
	maintenance, err := storage.BeginMaintenance(ctx, z.store)
	if err != nil {
		return err
	}
	defer maintenance.Close()
	work := maintenance.Context()

	var converted, finished, waiting int
	var freed, stored int64
	for _, file := range scan.Folded {
		if restoreAllInProgress(z.store) {
			return nil
		}
		identity := nativeZstIdentityOf(file.Info)
		if nativezst.DataReleased(file.Info) || z.skips(file.Path, identity) {
			continue
		}
		err := z.filesystem.FinishNativeZst(work, z.source, file)
		if err == nil {
			// APFS may keep some extents of a hole-punched file allocated, for
			// one real 56 MB file 580 KiB, and every later pass then re-proved
			// and re-punched it. Count only what was freed, and leave a file
			// whose blocks did not move alone until it changes.
			after, statErr := os.Lstat(file.Path)
			if statErr != nil {
				continue
			}
			released := nativezst.AllocatedBytes(file.Info) - nativezst.AllocatedBytes(after)
			if released > 0 {
				finished++
				freed += released
			}
			if !nativezst.DataReleased(after) {
				z.skip(file.Path, nativeZstIdentityOf(after))
			}
			continue
		}
		if work.Err() != nil {
			return maintenance.YieldError(work.Err())
		}
		if !errors.Is(err, mountfs.ErrNativeZstBusy) {
			z.skip(file.Path, identity)
			_, _ = fmt.Fprintf(z.diagnostics, "finish folding Codex .zst %s: %v\n", file.Path, err)
		}
	}
	candidates := make([]nativezst.NativeFile, 0, len(scan.Candidates))
	settledBefore := time.Now().Add(-nativeZstSettle)
	for _, file := range scan.Candidates {
		if z.skips(file.Path, nativeZstIdentityOf(file.Info)) {
			continue
		}
		if file.Info.Size() < nativeZstMinimumBytes || nativezst.ChangedAfter(file.Info, settledBefore) {
			continue
		}
		candidates = append(candidates, file)
	}
	// The largest files free the most space per pass.
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Info.Size() > candidates[j].Info.Size() })
	deadline := time.Now().Add(nativeZstPassBudget)
	var worked time.Time
	var passErr error
	for _, file := range candidates {
		if !worked.IsZero() {
			restAfterWork(work, time.Since(worked))
		}
		if time.Now().After(deadline) || restoreAllInProgress(z.store) {
			break
		}
		worked = time.Now()
		prepared, err := nativezst.Prepare(work, z.source, file.Path)
		if err != nil {
			if work.Err() != nil {
				passErr = maintenance.YieldError(work.Err())
				break
			}
			if errors.Is(err, storage.ErrOperationLockHeld) {
				break
			}
			if errors.Is(err, nativezst.ErrChanged) || errors.Is(err, os.ErrNotExist) {
				continue
			}
			// A later, cheaper file may still fit; this one is retried once
			// folding has freed some space.
			if errors.Is(err, storage.ErrBudgetExceeded) {
				waiting++
				continue
			}
			z.skip(file.Path, nativeZstIdentityOf(file.Info))
			if !errors.Is(err, codexzstd.ErrNotReproducible) && !errors.Is(err, nativezst.ErrNotWorthwhile) {
				_, _ = fmt.Fprintf(z.diagnostics, "fold Codex .zst %s: %v\n", file.Path, err)
			}
			continue
		}
		// Re-check right before the step that releases the file's blocks: a
		// restore-all that began during Prepare must find nothing new folded.
		if restoreAllInProgress(z.store) {
			nativezst.Discard(prepared)
			break
		}
		if err := z.filesystem.ConvertNativeZst(z.store, prepared); err != nil {
			if !errors.Is(err, nativezst.ErrMarkerKept) {
				nativezst.Discard(prepared)
			}
			if !errors.Is(err, mountfs.ErrNativeZstBusy) && !errors.Is(err, nativezst.ErrChanged) {
				_, _ = fmt.Fprintf(z.diagnostics, "convert Codex .zst %s: %v\n", file.Path, err)
			}
			continue
		}
		converted++
		freed += nativezst.AllocatedBytes(file.Info)
		stored += prepared.NewStoredBytes
	}
	if converted+finished > 0 || waiting > 0 {
		_, _ = fmt.Fprintf(z.diagnostics, "%s folded %d Codex .zst file(s): freed %s, stored %s new; %d waiting for disk space\n",
			time.Now().UTC().Format(time.RFC3339Nano), converted+finished, formatBytes(freed), formatBytes(stored), waiting)
	}
	if converted+finished > 0 {
		if z.refresh != nil {
			z.refresh()
		}
	}
	if passErr == nil && time.Since(z.lastSweep) >= nativeZstSweepEvery {
		result, err := nativezst.Sweep(work, z.store, z.source, scan, time.Now())
		if err != nil {
			return errors.Join(passErr, err)
		}
		z.lastSweep = time.Now()
		if result.Released+result.Repaired > 0 {
			_, _ = fmt.Fprintf(z.diagnostics, "%s Codex .zst sweep: released %d manifest(s), repaired %d marker(s)\n",
				time.Now().UTC().Format(time.RFC3339Nano), result.Released, result.Repaired)
		}
	}
	return passErr
}

// restAfterWork keeps folding inside the service to about a third of one core.
// It shares the process with file reads, so its priority cannot be lowered.
func restAfterWork(ctx context.Context, worked time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(min(2*worked, 10*time.Second)):
	}
}

// withNativeFootprint adds the native session tree to the storage figures, so
// the saved percentage compares all session content with everything on disk.
func withNativeFootprint(nativeRoot string, scan func(context.Context, storage.Options) (storage.Inventory, error)) func(context.Context, storage.Options) (storage.Inventory, error) {
	return func(ctx context.Context, options storage.Options) (storage.Inventory, error) {
		inventory, err := scan(ctx, options)
		if err != nil || nativeRoot == "" {
			return inventory, err
		}
		native, nativeErr := nativezst.ScanNative(ctx, nativeRoot)
		if nativeErr != nil {
			return inventory, nil
		}
		inventory.LogicalSessionBytes += native.Footprint.LogicalBytes
		inventory.TotalPhysicalBytes += native.Footprint.PhysicalBytes
		return inventory, nil
	}
}

type FSNativeZstStatus struct {
	NativeRoot string                 `json:"native_root"`
	Supported  bool                   `json:"supported"`
	Footprint  nativezst.Footprint    `json:"footprint"`
	Manifests  int                    `json:"manifests"`
	Restored   int                    `json:"restored,omitempty"`
	Failures   []string               `json:"failures,omitempty"`
	Sweep      *nativezst.SweepResult `json:"sweep,omitempty"`
}

func newFSNativeZstCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "native-zst",
		Short: "Inspect or restore Codex-compressed rollouts folded into the store",
	}
	command.AddCommand(newFSNativeZstStatusCommand(), newFSNativeZstRestoreCommand())
	return command
}

func resolveNativeZstPaths(codexHome string, storeDir string, nativeRoot string) (string, string, error) {
	home, err := codex.ResolveHome(codexHome)
	if err != nil {
		return "", "", err
	}
	if nativeRoot == "" {
		nativeRoot = filepath.Join(home, "fold-native")
	}
	return resolveFoldStore(home, storeDir), filepath.Clean(nativeRoot), nil
}

func newFSNativeZstStatusCommand() *cobra.Command {
	var codexHome, storeDir, nativeRoot string
	var jsonOutput bool
	command := &cobra.Command{
		Use:   "status",
		Short: "Report folded and unfolded Codex .zst rollouts",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			store, root, err := resolveNativeZstPaths(codexHome, storeDir, nativeRoot)
			if err != nil {
				return err
			}
			scan, err := nativezst.ScanNative(command.Context(), root)
			if err != nil {
				return err
			}
			entries, _ := os.ReadDir(nativezst.ManifestRoot(store))
			status := FSNativeZstStatus{NativeRoot: root, Supported: codexzstd.Supported(), Footprint: scan.Footprint, Manifests: len(entries)}
			if jsonOutput {
				return writeJSON(command, status)
			}
			footprint := status.Footprint
			_, err = fmt.Fprintf(command.OutOrStdout(), "supported=%t folded=%d (%s encoded, %s decoded) unfolded=%d (%s) manifests=%d native_on_disk=%s\n",
				status.Supported, footprint.FoldedFiles, formatBytes(footprint.FoldedEncodedBytes), formatBytes(footprint.FoldedLogicalBytes),
				footprint.CompressedFiles, formatBytes(footprint.CompressedBytes), status.Manifests, formatBytes(footprint.PhysicalBytes))
			return err
		},
	}
	command.Flags().StringVar(&codexHome, "codex-home", "", "Codex home directory; defaults to CODEX_HOME or ~/.codex")
	command.Flags().StringVar(&storeDir, "store", "", "Fold store directory; defaults to <codex-home>/fold-store")
	command.Flags().StringVar(&nativeRoot, "native-root", "", "Native rollout root; defaults to <codex-home>/fold-native")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Emit JSON output")
	return command
}

func newFSNativeZstRestoreCommand() *cobra.Command {
	var codexHome, storeDir, nativeRoot string
	var all, apply, jsonOutput bool
	command := &cobra.Command{
		Use:   "restore [path...]",
		Short: "Write folded Codex .zst files back as real files; required before downgrading CodexFold",
		Long: "Restore re-encodes each folded .zst from the store, writes the exact original bytes back in place and removes " +
			"its marker. Disable automatic folding first, or the service folds the files again. Dry-run unless --apply.",
		RunE: func(command *cobra.Command, args []string) error {
			if all == (len(args) != 0) {
				return errors.New("name folded files or pass --all")
			}
			store, root, err := resolveNativeZstPaths(codexHome, storeDir, nativeRoot)
			if err != nil {
				return err
			}
			// The service would release the blocks of a file being restored,
			// taking it for a conversion interrupted after its marker.
			if control, err := enroll.LoadControl(enroll.ControlPath(store)); err != nil {
				return err
			} else if control.Enabled && apply && !restoreAllInProgress(store) {
				// restore-all pauses the service's folding with its marker.
				return errors.New("automatic folding is enabled; turn it off before restoring folded .zst files")
			}
			source := nativezst.NewSource(store, storePacks{})
			defer source.Close()
			if apply {
				// Wait out a fold pass already running.
				gate, err := nativezst.WaitGate(command.Context(), store)
				if err != nil {
					return err
				}
				defer gate.Close()
			}
			paths := args
			if all {
				if apply {
					// A converted file that lost its marker is restorable once
					// the journal has put the marker back.
					if _, err := nativezst.RepairLostMarkers(command.Context(), store, root, source); err != nil {
						return err
					}
				}
				outstanding, err := nativezst.FindOutstanding(command.Context(), store, root, source)
				if err != nil {
					return err
				}
				// Every marked file counts, whatever it was renamed to.
				paths = append(paths[:0], outstanding.Marked...)
				paths = append(paths, outstanding.LostMarkers...)
			}
			status := FSNativeZstStatus{NativeRoot: root, Supported: codexzstd.Supported()}
			if apply {
				for _, path := range paths {
					if err := nativezst.Restore(command.Context(), source, path); err != nil {
						status.Failures = append(status.Failures, fmt.Sprintf("%s: %v", path, err))
						continue
					}
					status.Restored++
				}
			}
			if jsonOutput {
				if err := writeJSON(command, status); err != nil {
					return err
				}
			} else if _, err := fmt.Fprintf(command.OutOrStdout(), "candidates=%d restored=%d failed=%d dry_run=%t\n", len(paths), status.Restored, len(status.Failures), !apply); err != nil {
				return err
			}
			if len(status.Failures) != 0 {
				return fmt.Errorf("%d folded file(s) could not be restored", len(status.Failures))
			}
			return nil
		},
	}
	command.Flags().StringVar(&codexHome, "codex-home", "", "Codex home directory; defaults to CODEX_HOME or ~/.codex")
	command.Flags().StringVar(&storeDir, "store", "", "Fold store directory; defaults to <codex-home>/fold-store")
	command.Flags().StringVar(&nativeRoot, "native-root", "", "Native rollout root; defaults to <codex-home>/fold-native")
	command.Flags().BoolVar(&all, "all", false, "Restore every folded file under the native root")
	command.Flags().BoolVar(&apply, "apply", false, "Write the files; omitted means dry-run")
	command.Flags().BoolVar(&jsonOutput, "json", false, "Emit JSON output")
	return command
}

// storePacks gives the native .zst source the store's published packs.
type storePacks struct{}

func (storePacks) CurrentGeneration(store string) (string, error) {
	return pack.CurrentGeneration(store)
}

func (storePacks) Open(store string) (nativezst.Pack, error) {
	resolver, err := pack.Open(store, pack.OpenOptions{})
	if err != nil {
		return nil, err
	}
	return resolver, nil
}
