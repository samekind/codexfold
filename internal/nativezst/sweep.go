package nativezst

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/samekind/codexfold/internal/codexzstd"
	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/nsroots"
)

// NativeFile is one folded or foldable file found under the native root.
type NativeFile struct {
	Path   string
	Info   os.FileInfo
	Marker Marker
	Folded bool
}

// Scan is a walk of the native session tree.
type Scan struct {
	Candidates []NativeFile
	Folded     []NativeFile
	// References maps a manifest key to the folded files that use it.
	References map[string][]string
	// Unmarked indexes every unmarked file by inode (a list: the two trees
	// may be different filesystems with colliding numbers), so a file whose
	// marker was lost is found under any name. It replaces the narrower
	// file whose marker was lost.
	Unmarked  map[uint64][]NativeFile
	Footprint Footprint
}

// Footprint is what the native tree holds, decoded and on disk.
type Footprint struct {
	Files              int   `json:"files"`
	LogicalBytes       int64 `json:"logical_bytes"`
	PhysicalBytes      int64 `json:"physical_bytes"`
	CompressedFiles    int   `json:"compressed_files"`
	CompressedBytes    int64 `json:"compressed_bytes"`
	FoldedFiles        int   `json:"folded_files"`
	FoldedLogicalBytes int64 `json:"folded_logical_bytes"`
	FoldedEncodedBytes int64 `json:"folded_encoded_bytes"`
}

// ScanNative walks the served directories under root. A marker that
// cannot be read fails the scan: a sweep must never act on a partial view.
func ScanNative(ctx context.Context, root string) (Scan, error) {
	scan := Scan{References: make(map[string][]string), Unmarked: make(map[uint64][]NativeFile)}
	for _, directory := range nsroots.Names() {
		err := filepath.WalkDir(filepath.Join(root, directory), func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if errors.Is(walkErr, fs.ErrNotExist) {
					return nil
				}
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			info, err := entry.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			scan.Footprint.Files++
			scan.Footprint.PhysicalBytes += allocatedBytes(info)
			// Every file's marker is read, whatever its name: a folded file
			// that was renamed still needs its manifest, and
			// one that lost its marker must still be found by inode.
			marker, folded, err := ReadMarker(path)
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			file := NativeFile{Path: path, Info: info, Marker: marker, Folded: folded}
			if !folded && (strings.HasPrefix(entry.Name(), ".") || !IsCompressed(path)) {
				scan.Unmarked[inode(info)] = append(scan.Unmarked[inode(info)], file)
				scan.Footprint.LogicalBytes += info.Size()
				return nil
			}
			if folded {
				key, _ := ManifestKey(marker.Manifest)
				scan.References[key] = append(scan.References[key], path)
				scan.Folded = append(scan.Folded, file)
				scan.Footprint.FoldedFiles++
				scan.Footprint.FoldedLogicalBytes += marker.ContentBytes
				scan.Footprint.FoldedEncodedBytes += marker.EncodedBytes
				scan.Footprint.LogicalBytes += marker.ContentBytes
				return nil
			}
			scan.Candidates = append(scan.Candidates, file)
			scan.Unmarked[inode(info)] = append(scan.Unmarked[inode(info)], file)
			scan.Footprint.CompressedFiles++
			scan.Footprint.CompressedBytes += info.Size()
			scan.Footprint.LogicalBytes += decodedSize(path, info)
			return nil
		})
		if err != nil {
			return Scan{}, err
		}
	}
	return scan, nil
}

// IsCompressed reports whether the file at path holds zstd data, under any
// name. It only chooses how the file is stored; one that turns out not to be
// reproducible is left as it is.
func IsCompressed(path string) bool {
	file, err := openReadNoFollow(path)
	if err != nil {
		return false
	}
	defer file.Close()
	return codexzstd.IsFrame(file)
}

func decodedSize(path string, info os.FileInfo) int64 {
	// Non-blocking and regular-only: a FIFO swapped in must not hang the scan.
	file, err := openReadNoFollow(path)
	if err != nil {
		return info.Size()
	}
	defer file.Close()
	if current, err := file.Stat(); err != nil || !current.Mode().IsRegular() {
		return info.Size()
	}
	if size, err := codexzstd.ContentSize(file); err == nil {
		return size
	}
	return info.Size()
}

// Manifests younger than this may belong to a fold that has not converted
// its file yet; a key must also be missing from two scans this far apart
// before its content is released.
const sweepGrace = 15 * time.Minute

type sweepState struct {
	Version int              `json:"version"`
	Missing map[string]int64 `json:"missing"`
}

type SweepResult struct {
	Manifests  int `json:"manifests"`
	Referenced int `json:"referenced"`
	Pending    int `json:"pending"`
	Repaired   int `json:"repaired"`
	Released   int `json:"released"`
}

// Sweep releases manifests no folded file refers to any more: Codex deleted
// the file, or a restore made it real again. The released content leaves the
// store with the next pack build and GC.
// source, when given, lets a lost-marker file that holds some of its
// original bytes (an interrupted restore) be recognized; without it such a
// file keeps its manifest.
func Sweep(ctx context.Context, store string, source *Source, scan Scan, now time.Time) (SweepResult, error) {
	var result SweepResult
	entries, err := os.ReadDir(ManifestRoot(store))
	if errors.Is(err, fs.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	statePath := filepath.Join(StateRoot(store), "sweep.json")
	state := sweepState{Version: 1, Missing: make(map[string]int64)}
	if data, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(data, &state)
		if state.Missing == nil {
			state.Missing = make(map[string]int64)
		}
	}
	seen := make(map[string]bool)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		key := strings.TrimSuffix(entry.Name(), ".json")
		if _, err := ManifestKey(manifestRelative(key)); err != nil {
			continue
		}
		seen[key] = true
		result.Manifests++
		if len(scan.References[key]) != 0 {
			result.Referenced++
			delete(state.Missing, key)
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) < sweepGrace {
			result.Pending++
			continue
		}
		switch outcome, err := repairMarker(ctx, store, source, key, scan); {
		case err != nil:
			return result, err
		case outcome == markerRepaired:
			result.Repaired++
			delete(state.Missing, key)
			continue
		case outcome == markerRepairDeferred:
			// The converted file was seen but moved or changed before it
			// could be marked; the next sweep finds it where it is now.
			result.Pending++
			continue
		}
		first, missing := state.Missing[key]
		if !missing {
			state.Missing[key] = now.Unix()
			result.Pending++
			continue
		}
		if now.Sub(time.Unix(first, 0)) < sweepGrace {
			result.Pending++
			continue
		}
		if err := os.Remove(filepath.Join(ManifestRoot(store), entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return result, err
		}
		_ = os.Remove(journalPath(store, key))
		delete(state.Missing, key)
		result.Released++
	}
	for key := range state.Missing {
		if !seen[key] {
			delete(state.Missing, key)
		}
	}
	return result, writeDurableJSON(statePath, state)
}

type markerRepair int

const (
	// markerNotFound: no converted file for this record is in the tree.
	markerNotFound markerRepair = iota
	markerRepaired
	// markerRepairDeferred: the scan saw what may be the converted file, but
	// it moved, changed or could not be verified. Its manifest must stay.
	markerRepairDeferred
)

// repairMarker restores the marker of a converted file that lost its
// extended attribute, found by the inode its conversion journaled.
func repairMarker(ctx context.Context, store string, source *Source, key string, scan Scan) (markerRepair, error) {
	data, err := os.ReadFile(journalPath(store, key))
	if errors.Is(err, fs.ErrNotExist) {
		return markerNotFound, nil
	}
	if err != nil {
		return markerNotFound, err
	}
	var record journalRecord
	if err := json.Unmarshal(data, &record); err != nil || record.Key != key {
		return markerNotFound, nil
	}
	outcome := markerNotFound
	for _, file := range scan.Unmarked[record.Inode] {
		if file.Info.Size() != record.EncodedBytes || !hasHoles(file.Info) {
			continue
		}
		result, err := repairCandidate(ctx, store, source, record, file.Path)
		if err != nil || result == markerRepaired {
			return result, err
		}
		if result == markerRepairDeferred {
			outcome = markerRepairDeferred
		}
	}
	return outcome, nil
}

func repairCandidate(ctx context.Context, store string, source *Source, record journalRecord, path string) (markerRepair, error) {
	handle, err := openNoFollow(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
		return markerRepairDeferred, nil
	}
	if err != nil {
		return markerNotFound, err
	}
	defer handle.Close()
	verdict, marker, err := verifyLostMarker(ctx, store, source, record, handle)
	if err != nil {
		return markerNotFound, err
	}
	switch verdict {
	case lostMarkerOther:
		// A different file that reuses the inode number.
		return markerNotFound, nil
	case lostMarkerMoved, lostMarkerUnverified:
		return markerRepairDeferred, nil
	}
	if err := writeMarker(handle, marker); err != nil {
		return markerNotFound, err
	}
	return markerRepaired, durableSync(handle)
}

type lostMarkerVerdict int

const (
	lostMarkerConverted lostMarkerVerdict = iota
	// lostMarkerMoved: the handle is not (or no longer) the journaled,
	// unmarked, partly released inode.
	lostMarkerMoved
	// lostMarkerOther: same inode number, but its content is not the
	// converted file's.
	lostMarkerOther
	// lostMarkerUnverified: it holds data and no source was given to compare.
	lostMarkerUnverified
)

// verifyLostMarker decides, on an open handle, whether it is the converted
// file a journal record describes. A released range reads as zeros (even
// where a filesystem keeps extents allocated) and an interrupted restore
// writes original bytes from the start, so the converted file reads, byte by
// byte, as zero or as its original encoded content.
func verifyLostMarker(ctx context.Context, store string, source *Source, record journalRecord, handle *os.File) (lostMarkerVerdict, Marker, error) {
	info, err := handle.Stat()
	if err != nil {
		return lostMarkerMoved, Marker{}, err
	}
	if !info.Mode().IsRegular() || inode(info) != record.Inode || info.Size() != record.EncodedBytes || !hasHoles(info) {
		return lostMarkerMoved, Marker{}, nil
	}
	if _, marked, err := readMarkerFile(handle); err != nil {
		return lostMarkerMoved, Marker{}, err
	} else if marked {
		return lostMarkerMoved, Marker{}, nil
	}
	manifest, err := fold.LoadManifestPath(filepath.Join(ManifestRoot(store), record.Key+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		// Nothing left to restore from; the record is stale.
		return lostMarkerOther, Marker{}, nil
	}
	if err != nil {
		return lostMarkerMoved, Marker{}, err
	}
	marker := Marker{
		Version: MarkerVersion, Kind: MarkerKind, Profile: codexzstd.Profile, Manifest: manifestRelative(record.Key),
		EncodedBytes: record.EncodedBytes, EncodedSHA256: record.EncodedSHA256,
		ContentBytes: manifest.Source.Bytes, ContentSHA256: manifest.Source.SHA256,
	}
	zeros, err := readsAsZeros(ctx, handle)
	if err != nil || zeros {
		return lostMarkerConverted, marker, err
	}
	if source == nil {
		return lostMarkerUnverified, marker, nil
	}
	stream, err := source.Stream(ctx, marker)
	if err != nil {
		return lostMarkerUnverified, marker, err
	}
	defer stream.Close()
	consistent, err := zeroOrOriginal(ctx, handle, stream, record.EncodedBytes)
	if err != nil {
		return lostMarkerUnverified, marker, err
	}
	if !consistent {
		return lostMarkerOther, marker, nil
	}
	return lostMarkerConverted, marker, nil
}

// readsAsZeros reports whether every byte of the file reads as zero.
func readsAsZeros(ctx context.Context, file *os.File) (bool, error) {
	buffer := make([]byte, 1<<20)
	var offset int64
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, err := file.ReadAt(buffer, offset)
		for _, b := range buffer[:n] {
			if b != 0 {
				return false, nil
			}
		}
		offset += int64(n)
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// zeroOrOriginal reports whether each byte of file is zero or equal to the
// original byte at the same offset.
func zeroOrOriginal(ctx context.Context, file *os.File, original io.Reader, size int64) (bool, error) {
	have, want := make([]byte, 1<<20), make([]byte, 1<<20)
	var offset int64
	for offset < size {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		chunk := int64(len(want))
		if size-offset < chunk {
			chunk = size - offset
		}
		if _, err := io.ReadFull(original, want[:chunk]); err != nil {
			return false, err
		}
		if _, err := file.ReadAt(have[:chunk], offset); err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		for i := int64(0); i < chunk; i++ {
			if have[i] != 0 && have[i] != want[i] {
				return false, nil
			}
		}
		offset += chunk
	}
	return true, nil
}
