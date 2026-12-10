package nativezst

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Gate serializes the service's fold passes with restore-all across
// processes. A pass holds it for its whole duration and checks the restore
// marker only after taking it; restore-all writes its marker and then waits
// for the gate once, so no pass that began before the marker is still
// releasing blocks when it continues.
type Gate struct{ file *os.File }

func gatePath(store string) string { return filepath.Join(StateRoot(store), "gate.lock") }

// TryGate takes the gate without waiting; ok is false while it is held.
func TryGate(store string) (gate *Gate, ok bool, err error) {
	if err := os.MkdirAll(StateRoot(store), 0o700); err != nil {
		return nil, false, err
	}
	file, err := os.OpenFile(gatePath(store), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	locked, err := tryLockGate(file)
	if err != nil || !locked {
		_ = file.Close()
		return nil, false, err
	}
	return &Gate{file: file}, true, nil
}

// WaitGate takes the gate, waiting for a pass in progress to finish.
func WaitGate(ctx context.Context, store string) (*Gate, error) {
	for {
		gate, ok, err := TryGate(store)
		if err != nil || ok {
			return gate, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (g *Gate) Close() error {
	if g == nil || g.file == nil {
		return nil
	}
	err := errors.Join(unlockGate(g.file), g.file.Close())
	g.file = nil
	return err
}

// Outstanding is what still lives in the store rather than on disk.
type Outstanding struct {
	// Marked holds every file carrying a fold marker, whatever its name.
	Marked []string
	// LostMarkers holds converted files whose marker is gone, found by the
	// inode their conversion journaled. RepairLostMarkers puts the markers
	// back. A file that may be one but cannot be verified counts here too.
	LostMarkers []string
}

func (o Outstanding) Count() int { return len(o.Marked) + len(o.LostMarkers) }

// FindOutstanding walks both native trees. Anything that cannot be inspected
// fails the walk: restore readiness must never rest on a partial view.
// source lets a partly restored file be told apart from an unrelated one.
func FindOutstanding(ctx context.Context, store, root string, source *Source) (Outstanding, error) {
	var result Outstanding
	scan, err := ScanNative(ctx, root)
	if err != nil {
		return Outstanding{}, err
	}
	for _, file := range scan.Folded {
		result.Marked = append(result.Marked, file.Path)
	}
	records, corrupt, err := journalRecords(store)
	if err != nil {
		return Outstanding{}, err
	}
	// An unreadable record may be the only trace of a file that lost its
	// marker; readiness cannot be decided past it.
	if len(corrupt) != 0 {
		return Outstanding{}, fmt.Errorf("conversion journal record(s) cannot be read: %s; inspect them before deactivating", strings.Join(corrupt, ", "))
	}
	for _, record := range records {
		for _, file := range scan.Unmarked[record.Inode] {
			if file.Info.Size() != record.EncodedBytes || !hasHoles(file.Info) {
				continue
			}
			handle, err := openReadNoFollow(file.Path)
			if err != nil {
				return Outstanding{}, fmt.Errorf("re-check %s: %w", file.Path, err)
			}
			verdict, _, err := verifyLostMarker(ctx, store, source, record, handle)
			_ = handle.Close()
			if err != nil {
				return Outstanding{}, fmt.Errorf("re-check %s: %w", file.Path, err)
			}
			switch verdict {
			case lostMarkerMoved:
				return Outstanding{}, fmt.Errorf("%s changed while it was checked; retry", file.Path)
			case lostMarkerConverted, lostMarkerUnverified:
				result.LostMarkers = append(result.LostMarkers, file.Path)
			}
		}
	}
	return result, nil
}

// RepairLostMarkers restores the marker of every converted file that lost
// it, whatever it is named now, so it can be restored.
func RepairLostMarkers(ctx context.Context, store, root string, source *Source) (int, error) {
	scan, err := ScanNative(ctx, root)
	if err != nil {
		return 0, err
	}
	// Unreadable records are reported by FindOutstanding; the rest repair.
	records, _, err := journalRecords(store)
	if err != nil {
		return 0, err
	}
	repaired := 0
	for key := range records {
		outcome, err := repairMarker(ctx, store, source, key, scan)
		if err != nil {
			return repaired, err
		}
		if outcome == markerRepaired {
			repaired++
		}
	}
	return repaired, nil
}

func journalRecords(store string) (map[string]journalRecord, []string, error) {
	directory := filepath.Join(StateRoot(store), "journal")
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	records := make(map[string]journalRecord, len(entries))
	var corrupt []string
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		// writeDurableJSON's temporary files: a crash before their rename
		// leaves one behind, and it never became a record.
		if strings.HasPrefix(entry.Name(), ".tmp-") {
			continue
		}
		key := strings.TrimSuffix(entry.Name(), ".json")
		path := filepath.Join(directory, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, err
		}
		var record journalRecord
		if json.Unmarshal(data, &record) != nil || record.Key != key {
			corrupt = append(corrupt, path)
			continue
		}
		records[key] = record
	}
	return records, corrupt, nil
}
