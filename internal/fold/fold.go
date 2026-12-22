package fold

import (
	"bufio"
	"bytes"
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
	"strings"

	"github.com/samekind/codexfold/internal/cdc"
	"github.com/samekind/codexfold/internal/jsonraw"
	"github.com/samekind/codexfold/internal/storage"
)

type FoldOptions struct {
	// Opaque imports arbitrary bytes with CDC, without JSON parsing.
	Opaque               bool
	StoreDir             string
	ManifestPathOverride string
	Apply                bool
	Overwrite            bool
	RemoveSource         bool
	AllowActive          bool
	FieldThreshold       int64
	MaxJSONLineBytes     int64
	CDC                  cdc.Options
	Budget               storage.Checker
	ExistingReader       ObjectReader
	RecordIndex          DuplicateRecordIndex
	RecordThreshold      int64
	// Content, when set, is folded instead of session.RolloutPath and must be
	// exactly ContentBytes long. The caller proves its identity; RemoveSource
	// is not allowed.
	Content      io.Reader
	ContentBytes int64
	// NewBytesEstimate, when positive, prices the fold instead of assuming
	// every source byte is new. A dry run's NewStoredBytes is exact for the
	// same store, so a fold whose content the store already holds can run
	// on a nearly full disk.
	NewBytesEstimate int64
	beforeCommit     func() error
}

type Session struct {
	ID          string
	Title       string
	CWD         string
	RolloutPath string
	Archived    bool
}

type FoldResult struct {
	SessionID        string                      `json:"session_id"`
	SourcePath       string                      `json:"source_path"`
	ManifestPath     string                      `json:"manifest_path"`
	SourceBytes      int64                       `json:"source_bytes"`
	SourceSHA256     string                      `json:"source_sha256"`
	PartCount        int                         `json:"part_count"`
	FieldParts       int                         `json:"field_parts"`
	ResidualParts    int                         `json:"residual_parts"`
	RecordParts      int                         `json:"record_parts"`
	UniqueObjects    int                         `json:"unique_objects"`
	ReusedObjects    int                         `json:"reused_objects"`
	NewStoredBytes   int64                       `json:"new_stored_bytes"`
	OversizedLines   int64                       `json:"oversized_lines"`
	InvalidJSONLines int64                       `json:"invalid_json_lines"`
	Verified         bool                        `json:"verified"`
	DryRun           bool                        `json:"dry_run"`
	RemovedSource    bool                        `json:"removed_source"`
	Storage          *storage.MutationAccounting `json:"storage,omitempty"`
}

type DuplicateRecordIndex interface {
	IsDuplicateRecord(context.Context, [sha256.Size]byte, int64) (bool, error)
}

type plannedPart struct {
	kind string
	path string
	data []byte
}

func Fold(ctx context.Context, session Session, options FoldOptions) (FoldResult, error) {
	if options.StoreDir == "" {
		return FoldResult{}, errors.New("fold store directory is required")
	}
	if options.RemoveSource && !options.Apply {
		return FoldResult{}, errors.New("--remove-source requires --apply")
	}
	if options.RemoveSource && !session.Archived && !options.AllowActive {
		return FoldResult{}, errors.New("refusing to remove a non-archived rollout without --allow-active")
	}
	if options.FieldThreshold <= 0 {
		options.FieldThreshold = 4 * 1024
	}
	if options.MaxJSONLineBytes <= 0 {
		options.MaxJSONLineBytes = 32 * 1024 * 1024
	}
	if options.CDC.MinBytes <= 0 {
		options.CDC = cdc.Options{MinBytes: 4 * 1024, AverageBytes: 16 * 1024, MaxBytes: 64 * 1024}
	}
	if options.RecordThreshold <= 0 {
		options.RecordThreshold = max(options.FieldThreshold, options.CDC.MinBytes)
	}
	manifestPath := ManifestPath(options.StoreDir, session.ID)
	if options.ManifestPathOverride != "" {
		manifestPath = filepath.Clean(options.ManifestPathOverride)
		manifestRoot := filepath.Join(options.StoreDir, "manifests")
		relative, err := filepath.Rel(manifestRoot, manifestPath)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return FoldResult{}, errors.New("manifest override must remain inside the fold manifest directory")
		}
	}
	if options.Apply && !options.Overwrite {
		if _, err := os.Stat(manifestPath); err == nil {
			return FoldResult{}, fmt.Errorf("fold manifest already exists: %s", manifestPath)
		} else if err != nil && !os.IsNotExist(err) {
			return FoldResult{}, err
		}
	}

	var file *os.File
	var before os.FileInfo
	var content io.Reader
	contentBytes := options.ContentBytes
	if options.Content != nil {
		if options.RemoveSource || contentBytes < 0 {
			return FoldResult{}, errors.New("a streamed fold needs an exact size and keeps its source")
		}
		content = options.Content
	} else {
		var err error
		file, err = os.Open(session.RolloutPath)
		if err != nil {
			return FoldResult{}, fmt.Errorf("open rollout: %w", err)
		}
		defer file.Close()
		before, err = file.Stat()
		if err != nil {
			return FoldResult{}, fmt.Errorf("stat rollout: %w", err)
		}
		content, contentBytes = file, before.Size()
	}
	var storageAssessment storage.Assessment
	if options.Apply {
		budget := options.Budget
		if budget == nil {
			guard, err := storage.DefaultGuard(options.StoreDir)
			if err != nil {
				return FoldResult{}, err
			}
			budget = guard
		}
		persistentBytes, err := estimateFoldStorageBytes(contentBytes)
		if options.NewBytesEstimate > 0 {
			persistentBytes, err = estimateFoldStorageBytes(options.NewBytesEstimate)
		}
		if err != nil {
			return FoldResult{}, err
		}
		maximumObjectBytes := min(contentBytes, max(options.CDC.MaxBytes, options.MaxJSONLineBytes))
		temporaryBytes, err := estimateFoldStorageBytes(maximumObjectBytes)
		if err != nil {
			return FoldResult{}, err
		}
		reclaimableBytes := int64(0)
		if options.RemoveSource {
			reclaimableBytes = contentBytes
		}
		storageAssessment, err = budget.Check(ctx, storage.Projection{
			Operation: "fold", AdditionalPersistentBytes: persistentBytes,
			TemporaryBytes: temporaryBytes, TemporaryPersistentOverlapBytes: min(temporaryBytes, persistentBytes),
			ReclaimableBytes: reclaimableBytes,
		})
		if err != nil {
			return FoldResult{}, err
		}
		lock, err := storage.AcquireOperationLock(options.StoreDir, "objects")
		if err != nil {
			return FoldResult{}, err
		}
		defer lock.Close()
	}

	manifestVersion, manifestKind := ManifestVersion, ManifestKind
	if options.RecordIndex != nil {
		manifestVersion, manifestKind = ManifestVersionV2, ManifestKindV2
	}
	manifest := Manifest{
		Version:   manifestVersion,
		Kind:      manifestKind,
		CreatedAt: newManifestTimestamp(),
		Session: ManifestSession{
			ID: session.ID, Title: session.Title, CWD: session.CWD,
			RolloutPath: session.RolloutPath, Archived: session.Archived,
		},
		Settings: ManifestSettings{
			FieldThreshold: options.FieldThreshold, MaxJSONLineBytes: options.MaxJSONLineBytes,
			CDCMinBytes: options.CDC.MinBytes, CDCAverageBytes: options.CDC.AverageBytes,
			CDCMaxBytes: options.CDC.MaxBytes, Compression: "zstd",
			RecordThreshold: options.RecordThreshold,
		},
		Parts: make([]Part, 0),
	}
	result := FoldResult{
		SessionID: session.ID, SourcePath: session.RolloutPath,
		ManifestPath: manifestPath, DryRun: !options.Apply,
	}
	store := NewObjectStore(options.StoreDir)
	committed := false
	defer func() {
		if options.Apply && !committed {
			store.DiscardCreated()
		}
	}()
	objectReader := ObjectReader(store)
	if options.ExistingReader != nil {
		objectReader = fallbackObjectReader{primary: store, fallback: options.ExistingReader}
	}
	sourceHash := sha256.New()
	reconstructionHash := sha256.New()
	var reconstructionBytes int64

	appendPart := func(kind string, path string, data []byte) error {
		if len(data) == 0 {
			return nil
		}
		digest := sha256.Sum256(data)
		ref := ObjectRef{SHA256: hex.EncodeToString(digest[:]), RawBytes: int64(len(data))}
		reused := options.ExistingReader != nil && options.ExistingReader.HasObject(ref)
		var err error
		if !reused {
			ref, reused, err = store.Put(data, options.Apply)
		}
		if err != nil {
			return err
		}
		manifest.Parts = append(manifest.Parts, Part{Kind: kind, JSONPath: path, Object: ref})
		_, _ = reconstructionHash.Write(data)
		reconstructionBytes += int64(len(data))
		if kind == PartField {
			result.FieldParts++
		} else if kind == PartRecord {
			result.RecordParts++
		} else {
			result.ResidualParts++
		}
		if reused {
			result.ReusedObjects++
		} else {
			result.UniqueObjects++
			result.NewStoredBytes += ref.StoredBytes
		}
		return nil
	}
	chunker, err := cdc.New(options.CDC, func(chunk cdc.Chunk) error {
		return appendPart(PartResidual, "", chunk.Data)
	})
	if err != nil {
		return FoldResult{}, err
	}
	flushResidual := func() error { return chunker.Finish() }
	plannedStorageCost := func(parts []plannedPart) (int64, error) {
		var total int64
		for _, part := range parts {
			ref, _, err := store.Put(part.data, false)
			if err != nil {
				return 0, err
			}
			reused := store.HasObject(ref) || (options.ExistingReader != nil && options.ExistingReader.HasObject(ref))
			if !reused {
				if total > math.MaxInt64-ref.StoredBytes {
					return 0, errors.New("record component storage estimate overflow")
				}
				total += ref.StoredBytes
			}
		}
		return total, nil
	}
	processLine := func(line []byte) error {
		if options.RecordIndex != nil && int64(len(line)) >= options.RecordThreshold {
			digest := sha256.Sum256(line)
			duplicate, err := options.RecordIndex.IsDuplicateRecord(ctx, digest, int64(len(line)))
			if err != nil {
				return err
			}
			if duplicate {
				components, err := planRecordComponents(line, options)
				if err != nil {
					return err
				}
				componentCost, err := plannedStorageCost(components)
				if err != nil {
					return err
				}
				recordRef, _, err := store.Put(line, false)
				if err != nil {
					return err
				}
				recordReused := store.HasObject(recordRef) || (options.ExistingReader != nil && options.ExistingReader.HasObject(recordRef))
				recordCost := int64(0)
				if !recordReused {
					recordCost = recordRef.StoredBytes
				}
				worthPromoting := recordReused || (componentCost > 0 && recordCost <= componentCost/2)
				if len(components) > 1 && worthPromoting {
					if err := flushResidual(); err != nil {
						return err
					}
					return appendPart(PartRecord, "", line)
				}
			}
		}
		spans, err := jsonraw.FindStringSpans(line, options.FieldThreshold)
		if err != nil {
			result.InvalidJSONLines++
			return chunker.Write(line)
		}
		cursor := 0
		for _, span := range spans {
			if err := chunker.Write(line[cursor:span.Start]); err != nil {
				return err
			}
			if err := flushResidual(); err != nil {
				return err
			}
			if err := appendPart(PartField, span.Path, line[span.Start:span.End]); err != nil {
				return err
			}
			cursor = span.End
		}
		return chunker.Write(line[cursor:])
	}

	reader := bufio.NewReaderSize(io.LimitReader(content, contentBytes), 1024*1024)
	var line bytes.Buffer
	oversized := options.Opaque
	for {
		if err := ctx.Err(); err != nil {
			return FoldResult{}, err
		}
		fragment, readErr := reader.ReadSlice('\n')
		if len(fragment) > 0 {
			_, _ = sourceHash.Write(fragment)
			result.SourceBytes += int64(len(fragment))
			if oversized {
				if err := chunker.Write(fragment); err != nil {
					return FoldResult{}, err
				}
			} else if int64(line.Len()+len(fragment)) > options.MaxJSONLineBytes {
				oversized = true
				result.OversizedLines++
				if err := chunker.Write(line.Bytes()); err != nil {
					return FoldResult{}, err
				}
				line.Reset()
				if err := chunker.Write(fragment); err != nil {
					return FoldResult{}, err
				}
			} else {
				line.Write(fragment)
			}
		}
		switch {
		case readErr == nil:
			if !oversized {
				if err := processLine(line.Bytes()); err != nil {
					return FoldResult{}, err
				}
			}
			line.Reset()
			oversized = options.Opaque
		case errors.Is(readErr, bufio.ErrBufferFull):
			continue
		case errors.Is(readErr, io.EOF):
			if !oversized && line.Len() > 0 {
				if err := processLine(line.Bytes()); err != nil {
					return FoldResult{}, err
				}
			}
			if err := flushResidual(); err != nil {
				return FoldResult{}, err
			}
			goto complete
		default:
			return FoldResult{}, fmt.Errorf("read rollout: %w", readErr)
		}
	}

complete:
	if file != nil {
		if err := file.Close(); err != nil {
			return FoldResult{}, fmt.Errorf("close rollout after fold: %w", err)
		}
	} else if result.SourceBytes != contentBytes {
		return FoldResult{}, fmt.Errorf("streamed fold content is %d bytes, expected %d", result.SourceBytes, contentBytes)
	}
	result.SourceSHA256 = hex.EncodeToString(sourceHash.Sum(nil))
	manifest.Source = ManifestSource{Bytes: result.SourceBytes, SHA256: result.SourceSHA256}
	result.PartCount = len(manifest.Parts)
	reconstructedSHA := hex.EncodeToString(reconstructionHash.Sum(nil))
	result.Verified = reconstructionBytes == result.SourceBytes && reconstructedSHA == result.SourceSHA256
	if !result.Verified {
		return FoldResult{}, errors.New("fold segmentation verification failed")
	}
	if options.beforeCommit != nil {
		if err := options.beforeCommit(); err != nil {
			return FoldResult{}, fmt.Errorf("before fold commit: %w", err)
		}
	}
	if file != nil {
		after, err := os.Stat(session.RolloutPath)
		if err != nil {
			return FoldResult{}, fmt.Errorf("stat rollout after fold: %w", err)
		}
		if before.Size() != after.Size() || before.ModTime().UnixNano() != after.ModTime().UnixNano() || !os.SameFile(before, after) {
			return FoldResult{}, errors.New("rollout changed during fold; manifest was not committed")
		}
		if err := verifyCurrentSource(session.RolloutPath, before, manifest.Source); err != nil {
			return FoldResult{}, err
		}
	}
	if !options.Apply {
		return result, nil
	}
	if err := verifyStoredManifest(ctx, objectReader, manifest); err != nil {
		return FoldResult{}, err
	}
	if err := store.SyncPending(ctx); err != nil {
		return FoldResult{}, err
	}
	// A failure from here on may leave the manifest in place, so its objects
	// stay whatever happens.
	committed = true
	if err := writeManifestPath(manifestPath, manifest, options.Overwrite); err != nil {
		return FoldResult{}, err
	}
	if options.RemoveSource {
		if err := os.Remove(session.RolloutPath); err != nil {
			return FoldResult{}, fmt.Errorf("remove verified rollout source: %w", err)
		}
		result.RemovedSource = true
	}
	result.Storage = storage.CompleteAccounting(ctx, storageAssessment, options.StoreDir)
	return result, nil
}

func planRecordComponents(line []byte, options FoldOptions) ([]plannedPart, error) {
	parts := make([]plannedPart, 0, 4)
	chunker, err := cdc.New(options.CDC, func(chunk cdc.Chunk) error {
		data := append([]byte(nil), chunk.Data...)
		parts = append(parts, plannedPart{kind: PartResidual, data: data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	writeResidual := func(data []byte) error {
		if len(data) == 0 {
			return nil
		}
		return chunker.Write(data)
	}
	spans, err := jsonraw.FindStringSpans(line, options.FieldThreshold)
	if err != nil {
		if err := writeResidual(line); err != nil {
			return nil, err
		}
		if err := chunker.Finish(); err != nil {
			return nil, err
		}
		return parts, nil
	}
	cursor := 0
	for _, span := range spans {
		if err := writeResidual(line[cursor:span.Start]); err != nil {
			return nil, err
		}
		if err := chunker.Finish(); err != nil {
			return nil, err
		}
		parts = append(parts, plannedPart{kind: PartField, path: span.Path, data: append([]byte(nil), line[span.Start:span.End]...)})
		cursor = span.End
	}
	if err := writeResidual(line[cursor:]); err != nil {
		return nil, err
	}
	if err := chunker.Finish(); err != nil {
		return nil, err
	}
	return parts, nil
}

func estimateFoldStorageBytes(rawBytes int64) (int64, error) {
	const fixedOverhead = int64(1 << 20)
	if rawBytes < 0 {
		return 0, errors.New("fold byte estimate cannot be negative")
	}
	overhead := rawBytes/16 + fixedOverhead
	if rawBytes > math.MaxInt64-overhead {
		return 0, errors.New("fold byte estimate overflow")
	}
	return rawBytes + overhead, nil
}

func verifyCurrentSource(path string, initial os.FileInfo, source ManifestSource) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("reopen rollout for commit verification: %w", err)
	}
	hasher := sha256.New()
	bytesRead, copyErr := io.Copy(hasher, file)
	closeErr := file.Close()
	if copyErr != nil {
		return fmt.Errorf("rehash rollout for commit verification: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close rollout after commit verification: %w", closeErr)
	}
	after, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat rollout after commit verification: %w", err)
	}
	if initial.Size() != after.Size() || initial.ModTime().UnixNano() != after.ModTime().UnixNano() || !os.SameFile(initial, after) {
		return errors.New("rollout changed during fold; manifest was not committed")
	}
	if err := verifySourceDigest(hasher, bytesRead, source); err != nil {
		return fmt.Errorf("rollout changed during fold; manifest was not committed: %w", err)
	}
	return nil
}

func verifyStoredManifest(ctx context.Context, reader ObjectReader, manifest Manifest) error {
	hasher := sha256.New()
	var bytesWritten int64
	for _, part := range manifest.Parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		stream, err := reader.OpenObject(ctx, part.Object)
		if err != nil {
			return err
		}
		written, copyErr := io.Copy(hasher, stream)
		closeErr := stream.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		bytesWritten += written
	}
	return verifySourceDigest(hasher, bytesWritten, manifest.Source)
}

func VerifySession(ctx context.Context, storeDir string, sessionID string) (Manifest, error) {
	manifest, err := LoadManifest(storeDir, sessionID)
	if err != nil {
		return Manifest{}, err
	}
	if err := verifyStoredManifest(ctx, NewObjectStore(storeDir), manifest); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

// VerifyManifest reconstructs a manifest through the supplied reader and
// proves the exact byte count and SHA-256 recorded by that manifest.
func VerifyManifest(ctx context.Context, reader ObjectReader, manifest Manifest) error {
	if reader == nil {
		return errors.New("manifest verification reader is required")
	}
	if err := validateManifest(manifest); err != nil {
		return err
	}
	return verifyStoredManifest(ctx, reader, manifest)
}

func verifySourceDigest(hasher hash.Hash, bytesWritten int64, source ManifestSource) error {
	if bytesWritten != source.Bytes {
		return fmt.Errorf("reconstructed bytes %d, want %d", bytesWritten, source.Bytes)
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	if digest != source.SHA256 {
		return fmt.Errorf("reconstructed SHA-256 %s, want %s", digest, source.SHA256)
	}
	return nil
}
