package mountfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/samekind/codexfold/internal/vfs"
)

// NativeIdentity names one native file version across processes: the object
// (device and inode where the platform exposes them), size and mtime.
type NativeIdentity struct {
	Object    string `json:"object"`
	Size      int64  `json:"size"`
	ModTimeNs int64  `json:"mod_time_ns"`
}

func NativeFileIdentity(info os.FileInfo) NativeIdentity {
	return NativeIdentity{Object: fileObjectIdentity(info), Size: info.Size(), ModTimeNs: info.ModTime().UnixNano()}
}

// EnrollOptions supplies the work EnrollNativeFile cannot do itself.
type EnrollOptions struct {
	// Prepare folds source under id and opens the managed session.
	Prepare func(ctx context.Context, source, id string) (*vfs.Session, io.Closer, error)
	// Discard removes whatever Prepare created. It runs under the namespace
	// lock before the reservation is released, so no reload can observe
	// prepared state without its reservation. If it fails, the reservation is
	// kept and the startup cleanup sets the leftovers aside.
	Discard func(id string) error
	// ExternalWriter reports a writer that holds the native file outside the
	// mount (the mount itself sees its own handles).
	ExternalWriter func(nativePath string) (bool, error)
}

// ErrEnrollmentRejected means the file was not folded and was left untouched:
// it changed, gained a writer, or its route was claimed while it was prepared.
var ErrEnrollmentRejected = errors.New("native enrollment rejected")

// EnrollNativeFile folds the native file at route under id in one namespace
// transaction, the same one native replacements use:
//
//  1. publish id as Pending at route (reserves the id and the path);
//  2. prepare the managed session outside the locks (fold, snapshot, open);
//  3. under the rename and namespace locks, publish Path and the native
//     cleanup only if the file is still the version the planner observed,
//     nothing claimed the route and no writer holds it; then remove the native
//     file by identity.
//
// The native file is never removed before step 3 publishes, so a failure or a
// crash at any earlier point leaves it untouched; the Pending entry is removed
// here or by CleanupAbortedEnrollments on the next start.
func (f *Filesystem) EnrollNativeFile(ctx context.Context, id, route string, observed NativeIdentity, options EnrollOptions) error {
	prepare, discard := options.Prepare, options.Discard
	if !safeSessionID(id) || !namespaceFilePath(route) {
		return fmt.Errorf("%w: unsafe id or route", ErrEnrollmentRejected)
	}
	f.renameMu.Lock()
	f.mu.Lock()
	if f.namespaceStore == "" || f.nativeRoot == "" {
		f.mu.Unlock()
		f.renameMu.Unlock()
		return errors.New("native enrollment requires a managed store and native root")
	}
	source := nativePathFromRoot(f.nativeRoot, route)
	reject := func(reason string) error {
		f.mu.Unlock()
		f.renameMu.Unlock()
		return fmt.Errorf("%w: %s", ErrEnrollmentRejected, reason)
	}
	if reason := f.enrollmentBlockedLocked(id, route); reason != "" {
		return reject(reason)
	}
	before, err := os.Lstat(source)
	if err != nil || !before.Mode().IsRegular() || NativeFileIdentity(before) != observed {
		return reject("the native file changed after it was observed")
	}
	n := f.cloneManagedNamespaceLocked()
	n.Names[id] = managedName{Origin: route, Pending: true}
	if err := f.publishManagedNamespaceLocked(n); err != nil {
		f.mu.Unlock()
		f.renameMu.Unlock()
		return err
	}
	f.mu.Unlock()
	f.renameMu.Unlock()

	session, closer, prepareErr := prepare(ctx, source, id)
	owner := newSessionOwner(closer)
	// Prove, outside the locks, that the native file still holds exactly the
	// bytes that were folded. Under the locks below only its identity, size
	// and mtime are compared with this moment, so a same-size replacement is
	// caught even where the platform has no file object id.
	var verified os.FileInfo
	if prepareErr == nil && session != nil {
		verified, prepareErr = verifyNativeContent(source, session.State())
	}
	if prepareErr == nil && session != nil && options.ExternalWriter != nil {
		if busy, err := options.ExternalWriter(source); err != nil {
			prepareErr = fmt.Errorf("probe writers outside the mount: %w", err)
		} else if busy {
			prepareErr = fmt.Errorf("%w: another process has the native file open for writing", ErrEnrollmentRejected)
		}
	}

	f.renameMu.Lock()
	f.mu.Lock()
	defer f.renameMu.Unlock()
	defer f.mu.Unlock()
	abort := func(cause error) error {
		retireErr := owner.retire()
		if discard != nil {
			if err := discard(id); err != nil {
				// Keep the reservation: its leftovers are set aside at the
				// next start instead of being exposed without one.
				return errors.Join(cause, retireErr, fmt.Errorf("discard unpublished enrollment %s: %w", id, err))
			}
		}
		n := f.cloneManagedNamespaceLocked()
		delete(n.Names, id)
		publishErr := f.publishManagedNamespaceLocked(n)
		return errors.Join(cause, retireErr, publishErr)
	}
	if prepareErr != nil {
		return abort(fmt.Errorf("prepare native enrollment: %w", prepareErr))
	}
	if session == nil {
		return abort(errors.New("prepare native enrollment: no session"))
	}
	entry, ok := f.managedNamespace.Names[id]
	after, statErr := os.Lstat(source)
	switch {
	case !ok || !entry.Pending || entry.Origin != route:
		return abort(fmt.Errorf("%w: the reservation changed", ErrEnrollmentRejected))
	case statErr != nil || !os.SameFile(before, after) || NativeFileIdentity(after) != observed ||
		NativeFileIdentity(after) != NativeFileIdentity(verified):
		return abort(fmt.Errorf("%w: the native file changed while it was folded", ErrEnrollmentRejected))
	case f.nativePathBusyLocked(route):
		return abort(fmt.Errorf("%w: the native file is open for writing", ErrEnrollmentRejected))
	case f.paths[route] != "":
		return abort(fmt.Errorf("%w: the route is already managed", ErrEnrollmentRejected))
	case f.foldPaused != nil && f.foldPaused():
		return abort(fmt.Errorf("%w: folding is paused for restore-all", ErrEnrollmentRejected))
	}
	cleanup, err := newNativeCleanup(source, after, session.State().BaseSHA256)
	if err != nil {
		return abort(err)
	}
	n = f.cloneManagedNamespaceLocked()
	n.Names[id] = managedName{Origin: route, Path: route}
	n.Cleanup[route] = cleanup
	durable := true
	if err := f.publishManagedNamespaceLocked(n); err != nil {
		// The namespace file is replaced before its directory is synced;
		// once the replacement is visible the route is published. Only a
		// publish that never became visible may be undone. One that is
		// visible but not known to be durable keeps the native file: the
		// background retry removes it only after the namespace is synced.
		if f.managedNamespace.Names[id].Path != route {
			return abort(err)
		}
		durable = false
	}
	f.sessions[id], f.owners[id], f.paths[route] = session, owner, id
	delete(f.nativeAppends, filepath.Clean(source))
	f.ensureDirectoryChainLocked(path.Dir(route))
	f.bumpNamespaceVersion()
	if durable {
		if err := f.cleanupRenamedNativeLocked(route, cleanup); err == nil {
			n = f.cloneManagedNamespaceLocked()
			delete(n.Cleanup, route)
			_ = f.publishManagedNamespaceLocked(n)
		}
	}
	return nil
}

// enrollmentBlockedLocked explains why route cannot be enrolled under id now.
func (f *Filesystem) enrollmentBlockedLocked(id, route string) string {
	if _, exists := f.managedNamespace.Names[id]; exists {
		return "the id is already in use"
	}
	if _, exists := f.managedNamespace.Unresolved[id]; exists {
		return "the id is unresolved"
	}
	if f.paths[route] != "" {
		return "the route is already managed"
	}
	for _, entry := range f.managedNamespace.Names {
		if entry.Path == route || (entry.Pending && entry.Origin == route) {
			return "the route is already claimed"
		}
	}
	for _, conflict := range f.managedNamespace.Unresolved {
		for _, candidate := range conflict.Candidates {
			if candidate == route {
				return "the route belongs to an unresolved session"
			}
		}
	}
	if f.managedNamespace.Native[route] {
		return "the route is a native replacement awaiting its own fold"
	}
	if _, exists := f.managedNamespace.Cleanup[route]; exists {
		return "the route has a pending native cleanup"
	}
	if move := f.managedNamespace.Move; move != nil && (move.Source == route || move.Target == route) {
		return "the route is part of a native rename"
	}
	if f.nativePathBusyLocked(route) {
		return "the native file is open for writing"
	}
	return ""
}

// StalePendingReservations lists ids that were reserved (Pending, no route)
// when the store was loaded: an enrollment or replacement fold that stopped
// before publishing. No client ever saw them and their native file was never
// removed; whatever they prepared (manifest, snapshot, state) is discardable.
func (f *Filesystem) StalePendingReservations() []string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return append([]string(nil), f.stalePending...)
}

// EnrollmentExcludedRoutes lists every route enrollment must not pick up:
// managed paths, reservations, native replacements, pending cleanups and
// renames, and the candidate routes of unresolved legacy sessions.
func EnrollmentExcludedRoutes(store string) (map[string]bool, error) {
	n, err := readManagedNamespace(store)
	if err != nil {
		return nil, err
	}
	excluded := make(map[string]bool)
	for _, entry := range n.Names {
		if entry.Path != "" {
			excluded[entry.Path] = true
		}
		if entry.Pending {
			excluded[entry.Origin] = true
		}
	}
	for route := range n.Native {
		excluded[route] = true
	}
	for route := range n.Cleanup {
		excluded[route] = true
	}
	if n.Move != nil {
		excluded[n.Move.Source] = true
		excluded[n.Move.Target] = true
	}
	for _, conflict := range n.Unresolved {
		for _, candidate := range conflict.Candidates {
			excluded[candidate] = true
		}
	}
	return excluded, nil
}

// verifyNativeContent hashes source and compares it with the folded base. It
// returns the file's metadata from before the hash.
func verifyNativeContent(source string, state vfs.SessionState) (os.FileInfo, error) {
	file, err := os.Open(source)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	digest := sha256.New()
	written, err := io.Copy(digest, file)
	if err != nil {
		return nil, err
	}
	if written != state.BaseBytes || hex.EncodeToString(digest.Sum(nil)) != state.BaseSHA256 {
		return nil, fmt.Errorf("%w: the native file no longer matches the folded bytes", ErrEnrollmentRejected)
	}
	after, err := os.Lstat(source)
	if err != nil {
		return nil, err
	}
	if NativeFileIdentity(after) != NativeFileIdentity(info) {
		return nil, fmt.Errorf("%w: the native file changed while it was verified", ErrEnrollmentRejected)
	}
	return after, nil
}

// RetryNativeCleanups removes native files whose route is already published as
// managed but whose removal failed (on Windows, an open handle blocks it).
// Each file is removed only if it is still the exact version recorded.
func (f *Filesystem) RetryNativeCleanups() error {
	f.renameMu.Lock()
	defer f.renameMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.managedNamespace.Cleanup) == 0 {
		return nil
	}
	// Remove a native file only once the namespace that names its managed
	// replacement is known to be on disk.
	if err := f.syncNamespaceDirectoryLocked(); err != nil {
		return fmt.Errorf("namespace is not durable yet; native cleanups wait: %w", err)
	}
	n := f.cloneManagedNamespaceLocked()
	var errs []error
	for name, cleanup := range f.managedNamespace.Cleanup {
		if err := f.cleanupRenamedNativeLocked(name, cleanup); err != nil {
			if errors.Is(err, errNativeCleanupNotApplicable) {
				// A different file is there now (for example the one a
				// rollback restored): keep it and drop the stale cleanup.
				delete(n.Cleanup, name)
				continue
			}
			errs = append(errs, err)
			continue
		}
		delete(n.Cleanup, name)
	}
	if len(n.Cleanup) != len(f.managedNamespace.Cleanup) {
		errs = append(errs, f.publishManagedNamespaceLocked(n))
	}
	return errors.Join(errs...)
}

// ForgetNamesWithoutState removes entries whose managed object provably
// reached a terminal state (retired to native, purged, or a hidden entry with
// nothing left), where a crash came between that step and ForgetManagedName.
// gone must answer true only with positive evidence; a missing directory alone
// is not enough. Mounted and reserved entries are never touched.
func (f *Filesystem) ForgetNamesWithoutState(gone func(id string, hidden bool) bool) error {
	f.renameMu.Lock()
	defer f.renameMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.cloneManagedNamespaceLocked()
	changed := false
	for id, entry := range n.Names {
		if entry.Pending {
			continue
		}
		if _, mounted := f.sessions[id]; mounted {
			continue
		}
		if !gone(id, entry.Path == "") {
			continue
		}
		delete(n.Names, id)
		changed = true
	}
	if !changed {
		return nil
	}
	return f.publishManagedNamespaceLocked(n)
}

// DemoteIfShadowing turns a named entry that is about to be mounted for the
// first time into an unresolved one when a native file now exists at its
// route (it appeared after the route was published). The native file stays
// visible; the managed state is kept for an operator.
func (f *Filesystem) DemoteIfShadowing(id string) (bool, error) {
	f.renameMu.Lock()
	defer f.renameMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	entry, ok := f.managedNamespace.Names[id]
	if !ok || entry.Path == "" || entry.Pending || f.nativeRoot == "" {
		return false, nil
	}
	if _, mounted := f.sessions[id]; mounted || f.paths[entry.Path] == id {
		return false, nil
	}
	// A native file whose removal is still pending is this entry's own
	// original (an enrollment whose cleanup could not run yet), not a
	// newcomer.
	if _, pending := f.managedNamespace.Cleanup[entry.Path]; pending {
		return false, nil
	}
	if _, err := os.Lstat(nativePathFromRoot(f.nativeRoot, entry.Path)); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	n := f.cloneManagedNamespaceLocked()
	delete(n.Names, id)
	n.Unresolved[id] = RouteConflict{Candidates: []string{entry.Path}, Reason: "a native file appeared at the route before it was mounted", DetectedAt: time.Now().UTC().Format(time.RFC3339)}
	return true, f.publishManagedNamespaceLocked(n)
}
