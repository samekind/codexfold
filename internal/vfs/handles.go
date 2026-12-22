package vfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
)

type ReadHandle struct {
	session    *Session
	generation uint64
	base       *View
	baseBytes  int64
	file       *os.File
	backing    bool
	deltaBytes int64
	size       int64
	closeOnce  sync.Once
	closeErr   error
}

func (h *ReadHandle) Size() int64 { return h.size }

// Follow brings the size up to what the session holds now, so a file kept open
// sees later writes the way any open file does. It reports false when the
// session has moved to another generation and the handle must be reopened.
func (h *ReadHandle) Follow() (bool, error) {
	if h.session.State().Generation != h.generation {
		return false, nil
	}
	info, err := h.file.Stat()
	if err != nil {
		return false, err
	}
	h.size = info.Size()
	if !h.backing {
		h.deltaBytes = info.Size()
		h.size += h.baseBytes
	}
	return true, nil
}

func (h *ReadHandle) ReadAt(ctx context.Context, destination []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, errors.New("negative session read offset")
	}
	if len(destination) == 0 {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if offset >= h.size {
		return 0, io.EOF
	}
	if h.backing {
		limit := len(destination)
		if remaining := h.size - offset; int64(limit) > remaining {
			limit = int(remaining)
		}
		n, err := h.file.ReadAt(destination[:limit], offset)
		if err != nil && !errors.Is(err, io.EOF) {
			return n, err
		}
		if n < len(destination) {
			return n, io.EOF
		}
		return n, nil
	}
	written := 0
	if offset < h.baseBytes {
		need := len(destination)
		if remaining := h.baseBytes - offset; int64(need) > remaining {
			need = int(remaining)
		}
		n, err := h.base.ReadAt(ctx, destination[:need], offset)
		written += n
		offset += int64(n)
		if n != need {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return written, err
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return written, err
		}
	}
	if written < len(destination) && offset >= h.baseBytes && offset < h.size {
		deltaOffset := offset - h.baseBytes
		need := len(destination) - written
		if remaining := h.deltaBytes - deltaOffset; int64(need) > remaining {
			need = int(remaining)
		}
		n, err := h.file.ReadAt(destination[written:written+need], deltaOffset)
		written += n
		if err != nil && !errors.Is(err, io.EOF) {
			return written, err
		}
	}
	if written < len(destination) {
		return written, io.EOF
	}
	return written, nil
}

func (h *ReadHandle) Close() error {
	h.closeOnce.Do(func() {
		h.closeErr = errors.Join(h.file.Close(), h.session.releaseReader(h.generation))
	})
	return h.closeErr
}

type WriteHandle struct {
	session   *Session
	leasePath string
	lease     *os.File
	mu        sync.Mutex
	closed    bool
	dirty     bool
	// hasher holds the hash of the first hashBytes bytes of hashPath.
	hasher    hash.Hash
	hashPath  string
	hashBytes int64
	hashValid bool
	write     func(*os.File, []byte, int64) (int, error) // nil outside fault-injection tests
}

// Append writes data at the current end of the file.
func (h *WriteHandle) Append(ctx context.Context, data []byte) (int, error) {
	visible, err := h.session.VisibleInfo()
	if err != nil {
		return 0, err
	}
	return h.WriteAt(ctx, data, visible.Size)
}

// WriteAt leaves the file exactly as pwrite(2) would leave a plain one: the
// given bytes at the given offset, whatever they are. Nothing is inferred from
// the content. The kernel resends whole pages, so data often starts with bytes
// the file already holds; those are skipped, which keeps a resent page from
// unfolding the session and changes nothing a reader can see.
func (h *WriteHandle) WriteAt(ctx context.Context, data []byte, offset int64) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0, errors.New("writer is closed")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if offset < 0 || offset > math.MaxInt64-int64(len(data)) {
		return 0, errors.New("session write offset is out of range")
	}
	if len(data) == 0 {
		return 0, nil
	}
	visible, err := h.session.VisibleInfo()
	if err != nil {
		return 0, err
	}
	same, err := h.unchangedPrefix(ctx, data, offset, visible.Size)
	if err != nil {
		return 0, err
	}
	if same == len(data) {
		return len(data), nil
	}
	at := offset + int64(same)
	path, base, err := h.writableAt(ctx, at)
	if err != nil {
		return 0, err
	}
	if err := h.writeFile(path, data[same:], at-base); err != nil {
		return 0, err
	}
	return len(data), nil
}

// unchangedPrefix reports how many leading bytes of data the file already
// holds at offset.
func (h *WriteHandle) unchangedPrefix(ctx context.Context, data []byte, offset int64, size int64) (int, error) {
	if offset >= size {
		return 0, nil
	}
	reader, err := h.session.OpenReader()
	if err != nil {
		return 0, err
	}
	defer reader.Close()
	current := make([]byte, min(int64(len(data)), size-offset))
	n, err := reader.ReadAt(ctx, current, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	for index, value := range current[:n] {
		if data[index] != value {
			return index, nil
		}
	}
	return n, nil
}

// writableAt returns the file that holds the byte at offset and the offset at
// which that file starts. Only a change inside the folded base needs the
// session unfolded; everything after it lives in the delta.
func (h *WriteHandle) writableAt(ctx context.Context, offset int64) (string, int64, error) {
	state := h.session.State()
	if state.BackingPath == "" && offset >= state.BaseBytes {
		return state.DeltaPath, state.BaseBytes, nil
	}
	path, err := h.session.ensureBacking(ctx)
	return path, 0, err
}

func (h *WriteHandle) writeFile(path string, data []byte, offset int64) error {
	path = filepath.Clean(path)
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open session write target: %w", err)
	}
	original, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	write := h.write
	if write == nil {
		write = func(f *os.File, p []byte, off int64) (int, error) { return f.WriteAt(p, off) }
	}
	n, writeErr := write(file, data, offset)
	if n != len(data) && writeErr == nil {
		writeErr = io.ErrShortWrite
	}
	if writeErr != nil && n > 0 && offset >= original.Size() {
		// Part of an append must not stay behind a failed write. The writer
		// lease is held, so nothing else has extended the file.
		rollbackErr := file.Truncate(original.Size())
		if rollbackErr == nil {
			rollbackErr = file.Sync()
		}
		if rollbackErr == nil {
			n = 0
		} else {
			writeErr = errors.Join(writeErr, fmt.Errorf("rollback incomplete append: %w", rollbackErr))
		}
	}
	closeErr := file.Close()
	if n > 0 {
		h.dirty = true
		switch {
		case !h.hashValid || h.hashPath != path || offset < h.hashBytes:
			h.hashValid = false
		case offset == h.hashBytes && writeErr == nil:
			_, _ = h.hasher.Write(data)
			h.hashBytes += int64(n)
		}
	}
	return errors.Join(writeErr, closeErr)
}

func (h *WriteHandle) Truncate(ctx context.Context, size int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errors.New("writer is closed")
	}
	if size < 0 {
		return errors.New("negative truncate size")
	}
	visible, err := h.session.VisibleInfo()
	if err != nil {
		return err
	}
	if size == visible.Size {
		return nil
	}
	path, base, err := h.writableAt(ctx, size)
	if err != nil {
		return err
	}
	if err := os.Truncate(path, size-base); err != nil {
		return err
	}
	h.dirty = true
	if size-base < h.hashBytes {
		h.hashValid = false
	}
	return nil
}

func (h *WriteHandle) Sync() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.syncAndCheckpointLocked()
}

func (h *WriteHandle) syncAndCheckpointLocked() error {
	if h.closed {
		return errors.New("writer is closed")
	}
	state := h.session.State()
	path := state.DeltaPath
	if state.BackingPath != "" {
		path = state.BackingPath
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	if syncErr != nil || closeErr != nil {
		return errors.Join(syncErr, closeErr)
	}
	if !h.dirty {
		return nil
	}
	activeIdentity, err := h.activeIdentity(path)
	if err != nil {
		return err
	}
	if err := refreshSessionStateCheckpointWithActiveIdentity(h.session.statePath, state, &activeIdentity); err != nil {
		return err
	}
	h.dirty = false
	return nil
}

// activeIdentity hashes the file this handle wrote. The hash of the part that
// has not changed since the last sync is kept, so a session that only grows is
// not read again from the start on every sync.
func (h *WriteHandle) activeIdentity(path string) (sessionStateFileIdentity, error) {
	path = filepath.Clean(path)
	file, err := os.Open(path)
	if err != nil {
		return sessionStateFileIdentity{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return sessionStateFileIdentity{}, err
	}
	if !h.hashValid || h.hashPath != path || info.Size() < h.hashBytes {
		h.hasher, h.hashPath, h.hashBytes, h.hashValid = sha256.New(), path, 0, true
	}
	n, err := io.Copy(h.hasher, io.NewSectionReader(file, h.hashBytes, info.Size()-h.hashBytes))
	h.hashBytes += n
	if err == nil && h.hashBytes != info.Size() {
		err = errors.New("session file changed while it was hashed")
	}
	if err != nil {
		h.hashValid = false
		return sessionStateFileIdentity{}, err
	}
	if n > 0 && stateCheckpointBytesHashed != nil {
		stateCheckpointBytesHashed(n)
	}
	return sessionStateFileIdentity{Path: path, Bytes: h.hashBytes, SHA256: hex.EncodeToString(h.hasher.Sum(nil))}, nil
}

func (h *WriteHandle) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	var checkpointErr error
	if h.dirty {
		checkpointErr = h.syncAndCheckpointLocked()
	}
	h.closed = true
	unlockErr := unlockWriterFile(h.lease)
	closeErr := h.lease.Close()
	h.session.mu.Lock()
	h.session.writerOpen = false
	h.session.mu.Unlock()
	return errors.Join(checkpointErr, unlockErr, closeErr)
}
