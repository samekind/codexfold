package cli

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/pack"
	"github.com/samekind/codexfold/internal/vfs"
)

// refreshingObjectReader serves a session that was folded and published
// before the pack holding its objects existed: an enrolled file, or a native
// replacement. Its objects start out loose. The enrollment cycle then builds a
// pack and may retire those loose objects before the daemon's next reload
// moves the session onto the new pack. A read that misses both the loose
// store and the pack the session was opened with is retried against the
// store's current pack, opened on first need and reopened when it changes.
type refreshingObjectReader struct {
	store  string
	inner  vfs.ObjectReader
	opened io.Closer

	mu      sync.Mutex
	current *pack.Resolver
	// Superseded resolvers stay open until Close: a concurrent read may still
	// be using one. The daemon's next reload replaces the whole session, so
	// this list stays short.
	retired []*pack.Resolver
}

func newRefreshingObjectReader(store string, inner vfs.ObjectReader, opened io.Closer) *refreshingObjectReader {
	return &refreshingObjectReader{store: store, inner: inner, opened: opened}
}

func (r *refreshingObjectReader) ReadAt(ctx context.Context, ref fold.ObjectRef, dest []byte, offset int64) (int, error) {
	n, err := r.inner.ReadAt(ctx, ref, dest, offset)
	if err == nil || errors.Is(err, io.EOF) || ctx.Err() != nil {
		return n, err
	}
	current, refreshErr := r.currentPack()
	if refreshErr != nil || current == nil {
		return n, errors.Join(err, refreshErr)
	}
	return current.ReadAt(ctx, ref, dest, offset)
}

func (r *refreshingObjectReader) currentPack() (*pack.Resolver, error) {
	generation, err := pack.CurrentGeneration(r.store)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current != nil && r.current.Generation() == generation {
		return r.current, nil
	}
	next, err := pack.Open(r.store, pack.OpenOptions{})
	if err != nil {
		return nil, err
	}
	if r.current != nil {
		r.retired = append(r.retired, r.current)
	}
	r.current = next
	return next, nil
}

func (r *refreshingObjectReader) Close() error {
	r.mu.Lock()
	resolvers := append(r.retired, r.current)
	r.current, r.retired = nil, nil
	r.mu.Unlock()
	var errs []error
	for _, resolver := range resolvers {
		if resolver != nil {
			errs = append(errs, resolver.Close())
		}
	}
	if r.opened != nil {
		errs = append(errs, r.opened.Close())
	}
	return errors.Join(errs...)
}
