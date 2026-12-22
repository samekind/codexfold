package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/samekind/codexfold/internal/codex"
	"github.com/samekind/codexfold/internal/dirsync"
	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/mountfs"
	"github.com/samekind/codexfold/internal/pack"
	"github.com/samekind/codexfold/internal/storage"
	"github.com/samekind/codexfold/internal/vfs"
)

// Enrollment hands each selected native file to the daemon, which is the only
// writer of the managed namespace. The enrollment cycle may run inside the
// daemon (macOS, Linux) or in a separate worker (Windows); both write a request
// file and wait for the daemon's result. The daemon folds the file in its
// one namespace transaction (mountfs.EnrollNativeFile); the fold itself runs in
// a child process so a large rollout cannot inflate the daemon.

type enrollmentRequest struct {
	ID        string                 `json:"id"`
	Route     string                 `json:"route"`
	Observed  mountfs.NativeIdentity `json:"observed"`
	CreatedAt string                 `json:"created_at"`
	// Background marks a file an automatic cycle chose: nobody is waiting for
	// it, so it is folded at low priority.
	Background bool `json:"background,omitempty"`
}

type enrollmentResult struct {
	ID        string `json:"id"`
	Route     string `json:"route"`
	Committed bool   `json:"committed"`
	Rejected  bool   `json:"rejected,omitempty"`
	Error     string `json:"error,omitempty"`
	At        string `json:"at"`
}

func enrollmentRequestDirectory(store string) string {
	return filepath.Join(filepath.Clean(store), "fs", "requests", "enroll")
}

func newEnrollmentID() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return "file-" + hex.EncodeToString(random[:]), nil
}

func writeJSONAtomically(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeFileAtomically(path, append(data, '\n'))
}

// enrollNativeCandidate hands one file to the daemon; tests replace it.
var enrollNativeCandidate = func(ctx context.Context, store string, request enrollmentRequest) (enrollmentResult, error) {
	return submitEnrollment(ctx, store, request, 0)
}

// submitEnrollment writes a request and waits for the daemon's verdict.
func submitEnrollment(ctx context.Context, store string, request enrollmentRequest, poll time.Duration) (enrollmentResult, error) {
	directory := enrollmentRequestDirectory(store)
	requestPath := filepath.Join(directory, request.ID+".json")
	resultPath := filepath.Join(directory, request.ID+".result.json")
	if err := writeJSONAtomically(requestPath, request); err != nil {
		return enrollmentResult{}, err
	}
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	// A daemon picks a request up within a second. One that is still waiting
	// after this long means no daemon is serving this store.
	pickupDeadline := time.Now().Add(2 * time.Minute)
	for {
		// The daemon claims a request by renaming it before it starts work,
		// so the deadline only covers pickup, never a long fold.
		if time.Now().After(pickupDeadline) {
			if err := os.Remove(requestPath); err == nil {
				return enrollmentResult{}, errors.New("no daemon picked up the enrollment request; is `fs serve` running for this store?")
			}
		}
		if data, err := os.ReadFile(resultPath); err == nil {
			var result enrollmentResult
			if err := json.Unmarshal(data, &result); err != nil {
				return enrollmentResult{}, fmt.Errorf("decode enrollment result: %w", err)
			}
			_ = os.Remove(resultPath)
			return result, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return enrollmentResult{}, err
		}
		select {
		case <-ctx.Done():
			// An unclaimed request disappears. A claimed one is asked to stop,
			// and its result is cleaned later. The native file is safe either
			// way.
			if err := os.Remove(requestPath); errors.Is(err, os.ErrNotExist) {
				_ = os.WriteFile(filepath.Join(directory, request.ID+withdrawnSuffix), nil, 0o600)
			}
			return enrollmentResult{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

// withdrawnSuffix names the file that tells the daemon nobody wants a claimed
// request any more.
const withdrawnSuffix = ".withdrawn"

var errEnrollmentWithdrawn = errors.New("the enrollment request was withdrawn")

// untilWithdrawn cancels the returned context when the submitter gives up.
func untilWithdrawn(ctx context.Context, path string) (context.Context, func()) {
	watched, cancel := context.WithCancelCause(ctx)
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-watched.Done():
				return
			case <-ticker.C:
				if _, err := os.Lstat(path); err == nil {
					cancel(errEnrollmentWithdrawn)
					return
				}
			}
		}
	}()
	return watched, func() { cancel(nil) }
}

// processEnrollmentRequests runs in the daemon. Each request is answered
// exactly once; the request file is removed after its result is written.
func processEnrollmentRequests(ctx context.Context, filesystem *mountfs.Filesystem, home, store string) error {
	directory := enrollmentRequestDirectory(store)
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".result.json") {
			continue
		}
		// .working is a request this daemon claimed before it stopped.
		if strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".working") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		base := strings.TrimSuffix(strings.TrimSuffix(name, ".json"), ".working")
		requestPath := filepath.Join(directory, base+".working")
		if strings.HasSuffix(name, ".json") {
			// Claim it: from now on the submitter waits for the answer
			// however long the fold takes.
			if err := os.Rename(filepath.Join(directory, name), requestPath); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return err
			}
		}
		data, err := os.ReadFile(requestPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		name = base + ".json"
		var request enrollmentRequest
		result := enrollmentResult{At: time.Now().UTC().Format(time.RFC3339)}
		if err := json.Unmarshal(data, &request); err != nil || strings.TrimSuffix(name, ".json") != request.ID {
			result.Rejected, result.Error = true, "malformed enrollment request"
		} else if restoreAllInProgress(store) {
			result.ID, result.Route = request.ID, request.Route
			result.Rejected, result.Error = true, "restore-all is in progress; enrollment is paused"
		} else {
			result.ID, result.Route = request.ID, request.Route
			if route, named := filesystem.ManagedNamespaceSnapshot().Routes[request.ID]; named && route == request.Route {
				// Already published: a daemon that stopped after committing but
				// before answering is replaying its own request. Never discard
				// a published session; answer it again.
				result.Committed = true
			} else if named {
				result.Rejected, result.Error = true, "the id is already in use"
			} else {
				withdrawnPath := filepath.Join(directory, request.ID+withdrawnSuffix)
				foldCtx, stopWatching := untilWithdrawn(ctx, withdrawnPath)
				if request.Background {
					foldCtx = withBackgroundWork(foldCtx)
				}
				enrollErr := filesystem.EnrollNativeFile(foldCtx, request.ID, request.Route, request.Observed, mountfs.EnrollOptions{
					Prepare: func(ctx context.Context, source, id string) (*vfs.Session, io.Closer, error) {
						return prepareNativeEnrollment(ctx, home, store, source, id)
					},
					Discard: func(id string) error { return discardEnrollmentArtifacts(store, id) },
					ExternalWriter: func(nativePath string) (bool, error) {
						return nativeFileHasExternalWriter(ctx, home, request.Route, nativePath)
					},
				})
				withdrawn := errors.Is(context.Cause(foldCtx), errEnrollmentWithdrawn)
				stopWatching()
				_ = os.Remove(withdrawnPath)
				switch {
				case enrollErr == nil:
					result.Committed = true
					// A store's first enrollment has no pack yet; build one now
					// so a restart never finds managed state without a pack.
					ensurePackPublished(ctx, home, store)
				case withdrawn:
					result.Rejected, result.Error = true, errEnrollmentWithdrawn.Error()
				case errors.Is(enrollErr, context.Canceled):
					return enrollErr
				default:
					result.Rejected = errors.Is(enrollErr, mountfs.ErrEnrollmentRejected)
					result.Error = enrollErr.Error()
				}
			}
		}
		id := request.ID
		if id == "" {
			id = strings.TrimSuffix(name, ".json")
		}
		if err := writeJSONAtomically(filepath.Join(directory, id+".result.json"), result); err != nil {
			return err
		}
		if err := os.Remove(requestPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// prepareNativeEnrollment folds source under id in a child process, keeps a
// hard-linked snapshot of the native bytes until pack-only recovery is proven
// (native retirement removes it later, as for every enrollment), and opens the
// managed session. It never touches the native file itself.
func prepareNativeEnrollment(ctx context.Context, home, store, source, id string) (*vfs.Session, io.Closer, error) {
	if err := runEnrollmentCommand(ctx, []string{"fold", id, "--path", source, "--codex-home", home, "--store", store, "--apply"}); err != nil {
		return nil, nil, err
	}
	// A store's first enrollment builds its first pack before the route is
	// published: a restart must never find managed state that no pack can
	// open, and if the pack cannot be built the native file is left as is.
	if !packPublished(store) {
		if err := runEnrollmentCommand(ctx, []string{"pack", "build", "--codex-home", home, "--store", store}); err != nil {
			return nil, nil, fmt.Errorf("build the store's first pack: %w", err)
		}
	}
	maintenance, err := storage.BeginMaintenance(ctx, store)
	if err != nil {
		return nil, nil, err
	}
	defer maintenance.Close()
	// A new store has no pack until the first enrollment cycle builds one;
	// the freshly folded objects are loose and NamespaceReader serves them.
	var packed vfs.ObjectReader
	var closer io.Closer
	resolver, err := pack.Open(store, pack.OpenOptions{})
	switch {
	case err == nil:
		packed, closer = resolver, resolver
	case errors.Is(err, os.ErrNotExist) && !packPublished(store):
	default:
		return nil, nil, err
	}
	closeResolver := func() {
		if closer != nil {
			_ = closer.Close()
		}
	}
	manifest, err := fold.LoadManifest(store, id)
	if err != nil {
		closeResolver()
		return nil, nil, err
	}
	snapshot, err := retainCanonicalSnapshot(ctx, store, id, vfs.NativeFile{Path: source, Bytes: manifest.Source.Bytes, SHA256: manifest.Source.SHA256}, nil)
	if err != nil {
		closeResolver()
		return nil, nil, err
	}
	reader := newRefreshingObjectReader(store, mountfs.NamespaceReader(store, packed), closer)
	session, err := vfs.OpenSession(ctx, vfs.SessionOptions{Root: store, ManifestPath: fold.ManifestPath(store, id), Manifest: manifest, Reader: reader, NativeSnapshot: snapshot})
	if err != nil {
		_ = reader.Close()
		return nil, nil, err
	}
	return session, reader, nil
}

// discardEnrollmentArtifacts removes what a rejected or failed enrollment
// created in the store while the daemon is running. The id was never
// published, so nothing references it.
func discardEnrollmentArtifacts(store, id string) error {
	if !strings.HasPrefix(id, "file-") || !validSessionID(id) {
		return fmt.Errorf("refusing to discard %q: not an enrollment id", id)
	}
	var errs []error
	errs = append(errs, os.RemoveAll(filepath.Join(store, "fs", "sessions", id)))
	errs = append(errs, os.RemoveAll(filepath.Join(store, "fs", "snapshots", id)))
	if err := os.Remove(fold.ManifestPath(store, id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	// The caller drops the reservation next. Make the removals durable first,
	// so a power loss cannot bring back a state whose reservation is gone.
	for _, directory := range []string{filepath.Join(store, "fs", "sessions"), filepath.Join(store, "fs", "snapshots"), filepath.Dir(fold.ManifestPath(store, id))} {
		handle, err := os.Open(directory)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		err = dirsync.Sync(handle)
		_ = handle.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// setAsideUnpublished moves everything an unpublished reservation prepared
// (state, snapshot, manifest) under fs/retired instead of deleting it: after a
// restart nobody can tell whether the native file is still the same version,
// so the prepared copy is kept for the operator.
func setAsideUnpublished(store, id string) error {
	if !validSessionID(id) {
		return fmt.Errorf("unsafe id %q", id)
	}
	target := filepath.Join(store, "fs", "retired", id+"-unpublished-"+time.Now().UTC().Format("20060102T150405.000000000Z"))
	moves := [][2]string{
		{filepath.Join(store, "fs", "sessions", id), filepath.Join(target, "session")},
		{filepath.Join(store, "fs", "snapshots", id), filepath.Join(target, "snapshot")},
		{fold.ManifestPath(store, id), filepath.Join(target, "manifest.json")},
	}
	for _, move := range moves {
		if _, err := os.Lstat(move[0]); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := os.MkdirAll(target, 0o700); err != nil {
			return err
		}
		if err := os.Rename(move[0], move[1]); err != nil {
			return err
		}
	}
	return nil
}

// nativeFileHasExternalWriter looks for a writer outside the mount: through
// the Codex-visible path and the native path itself.
func nativeFileHasExternalWriter(ctx context.Context, home, route, nativePath string) (bool, error) {
	writers, err := enrollmentWriterProbe(ctx, []codex.Session{
		{ID: "visible", RolloutPath: homeRolloutPath(home, route)},
		{ID: "native", RolloutPath: nativePath},
	})
	if err != nil {
		return false, err
	}
	return writers["visible"] || writers["native"], nil
}

// ensurePackPublished builds the first pack of a store that has managed state
// but has never published one. It is a no-op once a pack exists.
func ensurePackPublished(ctx context.Context, home, store string) {
	if packPublished(store) {
		return
	}
	if states, _, err := vfs.DiscoverSessionStatesDetailedReadOnly(store); err != nil || len(states) == 0 {
		return
	}
	_ = runEnrollmentCommand(ctx, []string{"pack", "build", "--codex-home", home, "--store", store})
}

// cleanupStaleEnrollments runs once at daemon start, before any enrollment or
// replacement fold: reservations that stopped after preparing their session
// but before publishing are discarded, and answered requests that nobody
// collected are removed.
func cleanupStaleEnrollments(filesystem *mountfs.Filesystem, store string) error {
	var errs []error
	for _, id := range filesystem.StalePendingReservations() {
		// Release the reservation only once its leftovers are safely aside.
		if err := setAsideUnpublished(store, id); err != nil {
			errs = append(errs, fmt.Errorf("set aside unpublished enrollment %s: %w", id, err))
			continue
		}
		if err := filesystem.ForgetManagedName(id); err != nil {
			errs = append(errs, err)
		}
	}
	directory := enrollmentRequestDirectory(store)
	entries, err := os.ReadDir(directory)
	if err == nil {
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".result.json") || strings.HasSuffix(entry.Name(), withdrawnSuffix) {
				if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
					_ = os.Remove(filepath.Join(directory, entry.Name()))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// startEnrollmentRequests answers enrollment requests as they arrive. Polling
// a directory once a second is cheap and works for a worker in another
// process; the enrollment cycle waits on each answer.
func startEnrollmentRequests(ctx context.Context, filesystem *mountfs.Filesystem, home, store string, diagnostics io.Writer) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		previous := ""
		for {
			err := errors.Join(processEnrollmentRequests(ctx, filesystem, home, store), processNamespaceRequests(filesystem, store))
			ensurePackPublished(ctx, home, store)
			if err != nil && !errors.Is(err, context.Canceled) && err.Error() != previous {
				fmt.Fprintf(diagnostics, "enrollment requests: %v\n", err)
				previous = err.Error()
			}
			if err == nil {
				previous = ""
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return done
}

// packPublished reports whether the store has ever published a pack.
func packPublished(store string) bool {
	for _, name := range []string{"PUBLISHED", "CURRENT"} {
		if _, err := os.Lstat(filepath.Join(store, "packs", name)); err == nil {
			return true
		}
	}
	return false
}
