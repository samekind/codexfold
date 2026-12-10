package vfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/storage"
)

type SessionOptions struct {
	Root           string
	ManifestPath   string
	Manifest       fold.Manifest
	Reader         ObjectReader
	NativeSnapshot NativeFile
	DeferRecovery  bool
	Budget         storage.Checker
	BeforeCOWPhase func(string) error
}

type Session struct {
	mu               sync.Mutex
	state            SessionState
	statePath        string
	directory        string
	view             *View
	readerLeases     map[uint64]int
	readerLeaseFiles map[uint64]*storage.Lease
	writerOpen       bool
	recoveryDeferred bool
	budget           storage.Checker
	beforeCOWPhase   func(string) error
}

type VisibleInfo struct {
	Size       int64
	ModTime    time.Time
	Generation uint64
}

var (
	ErrWriterBusy              = errors.New("session writer lease is already held")
	ErrSessionRecoveryDeferred = errors.New("session recovery is deferred to periodic reload")
)

type WriterLeaseGuard struct {
	file *os.File
}

func OpenSession(ctx context.Context, options SessionOptions) (*Session, error) {
	session, _, err := openSession(ctx, options, false)
	return session, err
}

func OpenSessionWithWriter(ctx context.Context, options SessionOptions) (*Session, *WriteHandle, error) {
	return openSession(ctx, options, true)
}

func openSession(ctx context.Context, options SessionOptions, reserveWriter bool) (*Session, *WriteHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if options.Root == "" || options.ManifestPath == "" || !safeSessionID(options.Manifest.Session.ID) {
		return nil, nil, errors.New("session root, manifest path, and safe session ID are required")
	}
	if options.DeferRecovery && reserveWriter {
		return nil, nil, ErrSessionRecoveryDeferred
	}
	openError := func(err error) error {
		if !options.DeferRecovery || errors.Is(err, ErrSessionRecoveryDeferred) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrSessionRecoveryDeferred, err)
	}
	manifestPath := filepath.Clean(options.ManifestPath)
	manifestRoot := filepath.Join(filepath.Clean(options.Root), "manifests")
	if !pathWithin(manifestRoot, manifestPath) || manifestPath == manifestRoot {
		return nil, nil, errors.New("session manifest must be inside the managed manifest directory")
	}
	manifestIdentity, persistedManifest, err := captureManifestIdentity(manifestPath, options.Manifest.Session.ID, options.Manifest.Source.Bytes, options.Manifest.Source.SHA256)
	if err != nil {
		return nil, nil, openError(fmt.Errorf("verify requested session manifest: %w", err))
	}
	if !reflect.DeepEqual(persistedManifest, options.Manifest) {
		return nil, nil, openError(errors.New("requested session manifest differs from its on-disk contents"))
	}
	budget := options.Budget
	if budget == nil {
		guard, err := storage.DefaultGuard(options.Root)
		if err != nil {
			return nil, nil, err
		}
		shared := storage.SharedInventoryGuard{Guard: guard}
		shared.Prime()
		budget = shared
	}
	view, err := NewView(options.Manifest, options.Reader)
	if err != nil {
		return nil, nil, err
	}
	directory := filepath.Join(options.Root, "fs", "sessions", options.Manifest.Session.ID)
	statePath := filepath.Join(directory, "state.json")
	leasePath := filepath.Join(directory, "writer.lease")
	var state SessionState
	var reservedLease *os.File
	if options.DeferRecovery {
		state, err = InspectSessionState(statePath)
		if err != nil {
			return nil, nil, openError(fmt.Errorf("inspect published session state: %w", err))
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(directory), 0o700); err != nil {
			return nil, nil, fmt.Errorf("create virtual sessions directory: %w", err)
		}
		state, err = LoadSessionState(statePath)
		if errors.Is(err, os.ErrNotExist) {
			state, reservedLease, err = publishInitialSession(ctx, options, view, directory, reserveWriter)
			if err != nil {
				return nil, nil, err
			}
		} else if err != nil {
			return nil, nil, err
		}
	}
	cleanupReservedLease := func() {
		if reservedLease == nil {
			return
		}
		_ = unlockWriterFile(reservedLease)
		_ = reservedLease.Close()
	}
	if !options.DeferRecovery && reservedLease == nil && reserveWriter {
		reservedLease, err = acquireWriterLease(leasePath)
		if err != nil {
			return nil, nil, err
		}
	} else if !options.DeferRecovery && reservedLease == nil {
		if err := cleanupStaleWriterLease(leasePath); err != nil {
			return nil, nil, err
		}
	}
	if state.SessionID != options.Manifest.Session.ID || state.ManifestPath != manifestPath || state.ManifestSHA256 != manifestIdentity.SHA256 || state.BaseBytes != view.Size() || state.BaseSHA256 != options.Manifest.Source.SHA256 || state.NativeSnapshot != options.NativeSnapshot {
		cleanupReservedLease()
		return nil, nil, openError(errors.New("persisted session state does not match the requested manifest"))
	}
	if !pathWithin(directory, state.DeltaPath) || (state.BackingPath != "" && !pathWithin(directory, state.BackingPath)) {
		cleanupReservedLease()
		return nil, nil, openError(errors.New("persisted session state contains an unsafe data path"))
	}
	if info, err := managedRegularFileInfo(options.Root, state.DeltaPath); err != nil {
		cleanupReservedLease()
		return nil, nil, openError(fmt.Errorf("stat session delta: %w", err))
	} else if !info.Mode().IsRegular() {
		cleanupReservedLease()
		return nil, nil, openError(errors.New("session delta is not a regular file"))
	}
	if state.BackingPath != "" {
		if info, err := managedRegularFileInfo(options.Root, state.BackingPath); err != nil {
			cleanupReservedLease()
			return nil, nil, openError(fmt.Errorf("stat session backing: %w", err))
		} else if !info.Mode().IsRegular() {
			cleanupReservedLease()
			return nil, nil, openError(errors.New("session backing is not a regular file"))
		}
	}
	session := &Session{
		state: state, statePath: statePath, directory: directory, view: view,
		readerLeases: make(map[uint64]int), readerLeaseFiles: make(map[uint64]*storage.Lease),
		recoveryDeferred: options.DeferRecovery, budget: budget, beforeCOWPhase: options.BeforeCOWPhase,
	}
	var writer *WriteHandle
	if reservedLease != nil {
		session.writerOpen = true
		writer = &WriteHandle{session: session, leasePath: leasePath, lease: reservedLease}
	}
	if options.DeferRecovery {
		return session, nil, nil
	}
	if err := session.recover(ctx, reservedLease != nil); err != nil {
		if writer != nil {
			_ = writer.Close()
		}
		return nil, nil, err
	}
	if recovered, err := LoadSessionState(statePath); err == nil {
		session.state = recovered
	}
	return session, writer, nil
}

func managedRegularFileInfo(root string, path string) (os.FileInfo, error) {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if !filepath.IsAbs(root) || !pathWithin(root, path) || path == root {
		return nil, errors.New("managed file is outside its store")
	}
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return nil, err
	}
	storeRoot, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer storeRoot.Close()
	info, err := storeRoot.Lstat(relative)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("managed file is not a regular file")
	}
	return info, nil
}

func (s *Session) State() SessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *Session) MetadataPath() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.BackingPath != "" {
		return s.state.BackingPath
	}
	return s.state.DeltaPath
}

func (s *Session) VisibleInfo() (VisibleInfo, error) {
	s.mu.Lock()
	state := s.state
	s.mu.Unlock()
	path := state.DeltaPath
	if state.BackingPath != "" {
		path = state.BackingPath
	}
	info, err := os.Stat(path)
	if err != nil {
		return VisibleInfo{}, err
	}
	size := info.Size()
	if state.BackingPath == "" {
		size += state.BaseBytes
	}
	return VisibleInfo{Size: size, ModTime: info.ModTime(), Generation: state.Generation}, nil
}

func (s *Session) OpenReader() (*ReadHandle, error) {
	s.mu.Lock()
	state := s.state
	view := s.view
	if s.readerLeases[state.Generation] == 0 {
		leaseRoot := filepath.Join(s.directory, "leases")
		if err := os.Mkdir(leaseRoot, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			s.mu.Unlock()
			return nil, fmt.Errorf("create reader lease root: %w", err)
		}
		leaseDirectory := filepath.Join(s.directory, "leases", fmt.Sprintf("generation-%020d", state.Generation))
		lease, err := storage.AcquireLease(leaseDirectory, "reader")
		if err != nil {
			s.mu.Unlock()
			return nil, fmt.Errorf("acquire reader generation lease: %w", err)
		}
		s.readerLeaseFiles[state.Generation] = lease
	}
	s.readerLeases[state.Generation]++
	s.mu.Unlock()

	handle := &ReadHandle{session: s, generation: state.Generation, base: view, baseBytes: state.BaseBytes}
	var path string
	if state.BackingPath != "" {
		path = state.BackingPath
		handle.backing = true
	} else {
		path = state.DeltaPath
	}
	file, err := os.Open(path)
	if err != nil {
		_ = s.releaseReader(state.Generation)
		return nil, fmt.Errorf("open session reader file: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		_ = s.releaseReader(state.Generation)
		return nil, fmt.Errorf("stat session reader file: %w", err)
	}
	handle.file = file
	if handle.backing {
		handle.size = info.Size()
	} else {
		handle.deltaBytes = info.Size()
		handle.size = state.BaseBytes + info.Size()
	}
	return handle, nil
}

func (s *Session) releaseReader(generation uint64) error {
	s.mu.Lock()
	var lease *storage.Lease
	if s.readerLeases[generation] <= 1 {
		delete(s.readerLeases, generation)
		lease = s.readerLeaseFiles[generation]
		delete(s.readerLeaseFiles, generation)
	} else {
		s.readerLeases[generation]--
	}
	s.mu.Unlock()
	return lease.Close()
}

func (s *Session) OpenWriter() (*WriteHandle, error) {
	s.mu.Lock()
	if s.recoveryDeferred {
		s.mu.Unlock()
		return nil, ErrSessionRecoveryDeferred
	}
	if s.writerOpen {
		s.mu.Unlock()
		return nil, ErrWriterBusy
	}
	leasePath := filepath.Join(s.directory, "writer.lease")
	lease, err := acquireWriterLease(leasePath)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.writerOpen = true
	if err := s.refreshNativeRetirementLocked(); err != nil {
		s.writerOpen = false
		s.mu.Unlock()
		return nil, errors.Join(err, unlockWriterFile(lease), lease.Close())
	}
	s.mu.Unlock()
	return &WriteHandle{session: s, leasePath: leasePath, lease: lease}, nil
}

// OpenForegroundWriter lets a user's open preempt background reclamation.
// Real foreground writer exclusion remains unchanged; only a live maintenance
// registration authorizes the bounded, internal retry.
func (s *Session) OpenForegroundWriter() (*WriteHandle, error) {
	writer, err := s.OpenWriter()
	if !errors.Is(err, ErrWriterBusy) {
		return writer, err
	}
	store := filepath.Dir(filepath.Dir(filepath.Dir(s.directory)))
	requested, requestErr := storage.RequestForegroundAccess(store)
	if requestErr != nil || !requested {
		return nil, err
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		writer, err = s.OpenWriter()
		if !errors.Is(err, ErrWriterBusy) {
			return writer, err
		}
	}
	return nil, err
}

func acquireWriterLease(leasePath string) (*os.File, error) {
	lease, err := openWriterLeaseFile(leasePath, true)
	if err != nil {
		return nil, fmt.Errorf("create writer lease: %w", err)
	}
	locked, err := tryLockWriterFile(lease)
	if err != nil {
		_ = lease.Close()
		return nil, err
	}
	if !locked {
		_ = lease.Close()
		return nil, ErrWriterBusy
	}
	if err := lease.Truncate(0); err != nil {
		_ = unlockWriterFile(lease)
		_ = lease.Close()
		return nil, err
	}
	if _, err := fmt.Fprintf(lease, "%d\n", os.Getpid()); err != nil {
		_ = unlockWriterFile(lease)
		_ = lease.Close()
		return nil, fmt.Errorf("write writer lease: %w", err)
	}
	if err := lease.Sync(); err != nil {
		_ = unlockWriterFile(lease)
		_ = lease.Close()
		return nil, fmt.Errorf("sync writer lease: %w", err)
	}
	return lease, nil
}

// TryAcquireWriterLeaseGuard reserves the process-wide writer lease without
// changing its diagnostic payload. Recovery uses it to distinguish an
// abandoned transaction from one whose owner is still alive.
func TryAcquireWriterLeaseGuard(root string, sessionID string) (*WriterLeaseGuard, bool, error) {
	if root == "" || !safeSessionID(sessionID) {
		return nil, false, errors.New("session root and safe session ID are required")
	}
	leasePath := filepath.Join(filepath.Clean(root), "fs", "sessions", sessionID, "writer.lease")
	file, err := openWriterLeaseFile(leasePath, true)
	if err != nil {
		return nil, false, fmt.Errorf("open writer lease guard: %w", err)
	}
	locked, err := tryLockWriterFile(file)
	if err != nil {
		_ = file.Close()
		return nil, false, err
	}
	if !locked {
		_ = file.Close()
		return nil, false, nil
	}
	return &WriterLeaseGuard{file: file}, true, nil
}

func (g *WriterLeaseGuard) Close() error {
	if g == nil || g.file == nil {
		return nil
	}
	file := g.file
	g.file = nil
	return errors.Join(unlockWriterFile(file), file.Close())
}

func (s *Session) ensureBacking(ctx context.Context) (string, error) {
	s.mu.Lock()
	if s.state.BackingPath != "" {
		path := s.state.BackingPath
		s.mu.Unlock()
		return path, nil
	}
	currentGeneration := s.state.Generation
	baseBytes, baseSHA256 := s.state.BaseBytes, s.state.BaseSHA256
	s.mu.Unlock()

	reader, err := s.OpenReader()
	if err != nil {
		return "", err
	}
	defer reader.Close()
	if _, err := s.budget.Check(ctx, storage.Projection{
		Operation: "copy-on-write", AdditionalPersistentBytes: reader.Size(), TemporaryBytes: reader.Size(),
		TemporaryPersistentOverlapBytes: reader.Size(),
	}); err != nil {
		return "", err
	}
	temporary, err := os.CreateTemp(s.directory, ".backing-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temporary backing: %w", err)
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return "", err
	}
	sourceHash := sha256.New()
	// The backing replaces the folded base for good. Check the base prefix
	// against the hash the state recorded, so bytes a reader got wrong are
	// never made permanent: on real stores, base ranges once landed in a
	// backing as daemon heap memory and only a later scan noticed.
	baseHash := sha256.New()
	buffer := make([]byte, 1<<20)
	var offset int64
	for offset < reader.Size() {
		if err := ctx.Err(); err != nil {
			_ = temporary.Close()
			return "", err
		}
		need := len(buffer)
		if remaining := reader.Size() - offset; int64(need) > remaining {
			need = int(remaining)
		}
		n, readErr := reader.ReadAt(ctx, buffer[:need], offset)
		if n > 0 {
			_, _ = sourceHash.Write(buffer[:n])
			if offset < baseBytes {
				inBase := int64(n)
				if offset+inBase > baseBytes {
					inBase = baseBytes - offset
				}
				_, _ = baseHash.Write(buffer[:inBase])
			}
			if _, err := temporary.Write(buffer[:n]); err != nil {
				_ = temporary.Close()
				return "", fmt.Errorf("write temporary backing: %w", err)
			}
			offset += int64(n)
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			_ = temporary.Close()
			return "", readErr
		}
		if n == 0 {
			break
		}
	}
	if offset != reader.Size() {
		_ = temporary.Close()
		return "", errors.New("temporary backing source read ended early")
	}
	if baseSHA256 != "" && hex.EncodeToString(baseHash.Sum(nil)) != baseSHA256 {
		_ = temporary.Close()
		return "", errors.New("folded base read back with the wrong content; backing not created")
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("sync temporary backing: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return "", fmt.Errorf("close temporary backing: %w", err)
	}
	verified, err := hashNativePath(temporaryPath)
	if err != nil {
		return "", err
	}
	if verified.Bytes != reader.Size() || verified.SHA256 != hex.EncodeToString(sourceHash.Sum(nil)) {
		return "", errors.New("temporary backing verification failed")
	}
	operationID := fmt.Sprintf("cow-%020d", currentGeneration)
	if err := appendJournal(s.directory, JournalRecord{OperationID: operationID, SessionID: s.state.SessionID, Kind: "copy-on-write", Phase: "data-synced", TempPath: temporaryPath, Native: verified}); err != nil {
		return "", err
	}
	if s.beforeCOWPhase != nil {
		if err := s.beforeCOWPhase("before-publish"); err != nil {
			return "", err
		}
	}
	backingPath := filepath.Join(s.directory, fmt.Sprintf("backing-%020d.jsonl", currentGeneration+1))
	if err := replaceStateFile(temporaryPath, backingPath); err != nil {
		return "", fmt.Errorf("publish session backing: %w", err)
	}
	if err := syncStateDirectory(s.directory); err != nil {
		return "", err
	}
	candidate := s.state
	candidate.Generation = currentGeneration + 1
	candidate.BackingPath = backingPath
	if err := appendJournal(s.directory, JournalRecord{OperationID: operationID, SessionID: s.state.SessionID, Kind: "copy-on-write", Phase: "after-file-publish", Candidate: candidate, FinalPath: backingPath, Native: verified}); err != nil {
		return "", err
	}
	if s.beforeCOWPhase != nil {
		if err := s.beforeCOWPhase("after-file-publish"); err != nil {
			return "", err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Generation != currentGeneration || s.state.BackingPath != "" {
		return "", errors.New("session generation changed during copy-on-write")
	}
	next := s.state
	next.Generation++
	next.BackingPath = backingPath
	if err := publishSessionState(s.statePath, next); err != nil {
		return "", err
	}
	s.state = next
	if err := appendJournal(s.directory, JournalRecord{OperationID: operationID, SessionID: next.SessionID, Kind: "copy-on-write", Phase: "state-published", Candidate: next, FinalPath: backingPath, Native: verified}); err != nil {
		return "", err
	}
	if err := appendJournal(s.directory, JournalRecord{OperationID: operationID, SessionID: next.SessionID, Kind: "copy-on-write", Phase: "complete", Candidate: next, FinalPath: backingPath, Native: verified}); err != nil {
		return "", err
	}
	return backingPath, nil
}
func (s *Session) MaterializeCurrent(ctx context.Context, target string, overwrite bool) (NativeFile, error) {
	if target == "" {
		return NativeFile{}, errors.New("materialize target is required")
	}
	if !overwrite {
		if _, err := os.Stat(target); err == nil {
			return NativeFile{}, fmt.Errorf("materialize target already exists: %s", target)
		} else if !errors.Is(err, os.ErrNotExist) {
			return NativeFile{}, err
		}
	}
	reader, err := s.OpenReader()
	if err != nil {
		return NativeFile{}, err
	}
	defer reader.Close()
	reclaimableBytes := int64(0)
	if overwrite {
		if info, err := os.Stat(target); err == nil && info.Mode().IsRegular() {
			reclaimableBytes = info.Size()
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return NativeFile{}, err
		}
	}
	if _, err := s.budget.Check(ctx, storage.Projection{
		Operation: "materialize-current", AdditionalPersistentBytes: reader.Size(), TemporaryBytes: reader.Size(),
		TemporaryPersistentOverlapBytes: reader.Size(), ReclaimableBytes: reclaimableBytes,
	}); err != nil {
		return NativeFile{}, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return NativeFile{}, err
	}
	temporary, err := os.CreateTemp(filepath.Dir(target), ".materialize-*.tmp")
	if err != nil {
		return NativeFile{}, err
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return NativeFile{}, err
	}
	hasher := sha256.New()
	buffer := make([]byte, 1<<20)
	var offset int64
	for offset < reader.Size() {
		if err := ctx.Err(); err != nil {
			_ = temporary.Close()
			return NativeFile{}, err
		}
		need := len(buffer)
		if remaining := reader.Size() - offset; int64(need) > remaining {
			need = int(remaining)
		}
		n, readErr := reader.ReadAt(ctx, buffer[:need], offset)
		if n > 0 {
			_, _ = hasher.Write(buffer[:n])
			if _, err := temporary.Write(buffer[:n]); err != nil {
				_ = temporary.Close()
				return NativeFile{}, err
			}
			offset += int64(n)
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			_ = temporary.Close()
			return NativeFile{}, readErr
		}
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return NativeFile{}, err
	}
	if err := temporary.Close(); err != nil {
		return NativeFile{}, err
	}
	if overwrite {
		if err := replaceStateFile(temporaryPath, target); err != nil {
			return NativeFile{}, err
		}
	} else if err := os.Rename(temporaryPath, target); err != nil {
		return NativeFile{}, err
	}
	if err := syncStateDirectory(filepath.Dir(target)); err != nil {
		return NativeFile{}, err
	}
	expected := NativeFile{Path: target, Bytes: offset, SHA256: hex.EncodeToString(hasher.Sum(nil))}
	verified, err := hashNativePath(target)
	if err != nil {
		return NativeFile{}, err
	}
	if verified.Bytes != expected.Bytes || verified.SHA256 != expected.SHA256 {
		return NativeFile{}, errors.New("materialized current session verification failed")
	}
	return expected, nil
}

func hashNativePath(path string) (NativeFile, error) {
	file, err := os.Open(path)
	if err != nil {
		return NativeFile{}, err
	}
	hasher := sha256.New()
	bytesRead, copyErr := io.Copy(hasher, file)
	closeErr := file.Close()
	if copyErr != nil {
		return NativeFile{}, copyErr
	}
	if closeErr != nil {
		return NativeFile{}, closeErr
	}
	return NativeFile{Path: path, Bytes: bytesRead, SHA256: hex.EncodeToString(hasher.Sum(nil))}, nil
}
