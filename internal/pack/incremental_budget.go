package pack

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"time"
)

// estimateCompactedGeneration follows Build's encoded-block reuse decision.
// Unlike the incremental estimate, reused blocks occupy new pack bytes during
// a compaction, but they do not expand back to their much larger raw size.
// Loose or incompatible objects are conservatively priced as re-encoded raw
// data. The writer and storage guard still enforce the hard space limits.
func estimateCompactedGeneration(ctx context.Context, store string, looseSet map[string]int64, refs *referenceIndex, previous *Resolver, count, rawBytes, blockBytes int64) (int64, error) {
	rows := refs.rows(ctx)
	packed := newPreviousObjects(previous)
	var reencodedRaw, copiedEncoded int64
	for rows.Next() {
		ref := rows.Ref()
		digest, size := ref.SHA256, ref.RawBytes
		if loose, ok := looseSet[digest]; ok {
			encoded := looseEncodedEstimate(size, loose)
			if copiedEncoded > math.MaxInt64-encoded {
				return 0, errors.New("compacted generation projection overflow")
			}
			copiedEncoded += encoded
			continue
		}
		if previous == nil {
			if size < 0 || reencodedRaw > math.MaxInt64-size {
				return 0, errors.New("compacted generation projection overflow")
			}
			reencodedRaw += size
			continue
		}
		object, found, err := packed.lookup(digest)
		if err != nil {
			return 0, err
		}
		compatible := found && object.RawBytes == size
		for _, block := range object.Blocks {
			if block.RawBytes > blockBytes {
				compatible = false
			}
		}
		if !compatible {
			if size < 0 || reencodedRaw > math.MaxInt64-size {
				return 0, errors.New("compacted generation projection overflow")
			}
			reencodedRaw += size
			continue
		}
		for _, block := range object.Blocks {
			if block.StoredBytes < 0 || copiedEncoded > math.MaxInt64-block.StoredBytes {
				return 0, errors.New("compacted generation projection overflow")
			}
			copiedEncoded += block.StoredBytes
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	encodedBound, err := estimatedGenerationBytes(reencodedRaw)
	if err != nil {
		return 0, err
	}
	if copiedEncoded > math.MaxInt64-encodedBound {
		return 0, errors.New("compacted generation projection overflow")
	}
	return estimateGenerationMetadata(ctx, store, previous, count, rawBytes, blockBytes, copiedEncoded+encodedBound)
}

// Bound newly allocated bytes rather than charging shared payloads again.
func estimateIncrementalGeneration(ctx context.Context, store string, looseSet map[string]int64, refs *referenceIndex, previous *Resolver, count, rawBytes, blockBytes int64) (int64, error) {
	rows := refs.rows(ctx)
	packed := newPreviousObjects(previous)
	var added int64
	add := func(n int64) error {
		if n < 0 || added > math.MaxInt64-n {
			return errors.New("incremental projection overflow")
		}
		added += n
		return nil
	}
	for rows.Next() {
		ref := rows.Ref()
		digest, size := ref.SHA256, ref.RawBytes
		object, found, err := packed.lookup(digest)
		if err != nil {
			return 0, err
		}
		if loose, ok := looseSet[digest]; ok {
			if err := add(looseEncodedEstimate(size, loose)); err != nil {
				return 0, err
			}
		} else if !found || object.RawBytes != size {
			if err := add(size); err != nil {
				return 0, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	payload, err := estimatedGenerationBytes(added)
	if err != nil {
		return 0, err
	}
	return estimateGenerationMetadata(ctx, store, previous, count, rawBytes, blockBytes, payload)
}

// estimateGenerationMetadata adds the index, the recovery archive and the
// temporary reference index to payload. The archive holds the index and every
// manifest compressed. What the previous archive already holds is priced at
// its real size, and only manifests written since at their full size: pricing
// all of them uncompressed asked for 2.9 GB on a store whose metadata takes
// 0.6 GB, and refused builds that would have fit.
func estimateGenerationMetadata(ctx context.Context, store string, previous *Resolver, count, rawBytes, blockBytes, payload int64) (int64, error) {
	added := payload
	add := func(n int64) error {
		if n < 0 || added > math.MaxInt64-n {
			return errors.New("generation metadata projection overflow")
		}
		added += n
		return nil
	}
	const referenceRecordBytes = 128
	// At most one partial block per object, plus full blocks.
	blocks := rawBytes/blockBytes + count
	if count > math.MaxInt64/(4*referenceRecordBytes) || blocks > math.MaxInt64/(4*blockV3RecordBytes) {
		return 0, errors.New("generation metadata projection overflow")
	}
	index := count*objectV3RecordBytes + blocks*blockV3RecordBytes
	archived, archivedIndex, since := archivedMetadata(previous)
	for _, n := range []int64{64 << 20, count * referenceRecordBytes, index, max(0, index-archivedIndex), archived + archived/8} {
		if err := add(n); err != nil {
			return 0, err
		}
	}
	err := filepath.WalkDir(filepath.Join(store, "manifests"), func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().Before(since) {
			return nil
		}
		return add(info.Size() + 4096)
	})
	return added, err
}

// archivedMetadata returns the size of a generation's recovery archive, the
// size of the index inside it, and the time before which a manifest is in it.
// Without an archive everything counts as new.
func archivedMetadata(previous *Resolver) (int64, int64, time.Time) {
	if previous == nil || previous.v3 == nil {
		return 0, 0, time.Time{}
	}
	directory := filepath.Dir(previous.v3.objects.Name())
	archive, err := os.Lstat(filepath.Join(directory, recoveryArchiveFilename))
	if err != nil {
		return 0, 0, time.Time{}
	}
	written, err := os.Lstat(filepath.Join(directory, indexV3MetaFilename))
	if err != nil {
		return 0, 0, time.Time{}
	}
	meta := previous.v3.meta
	return archive.Size(), meta.ObjectCount*objectV3RecordBytes + meta.BlockCount*blockV3RecordBytes, written.ModTime().Add(-time.Hour)
}

// looseEncodedEstimate prices a loose object's packed blocks from its
// compressed size on disk rather than its raw size, which overstated a build
// of new session content about threefold and kept it from running on a
// nearly full disk. Pack blocks use a stronger level than loose objects, so
// a quarter more plus per-object slack is a safe bound; raw stays the cap.
func looseEncodedEstimate(rawBytes int64, stored int64) int64 {
	if rawBytes < 0 {
		return 0
	}
	if stored < 0 || stored > (math.MaxInt64-4096)/5*4 {
		return rawBytes
	}
	return min(rawBytes, stored*5/4+4096)
}
