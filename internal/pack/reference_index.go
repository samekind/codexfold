package pack

import (
	"bufio"
	"bytes"
	"container/heap"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/storage"
)

// A build carries every object the live manifests name, in digest order.
// referenceIndex is that list: a file of fixed-size records, each a digest and
// a raw length, sorted and without repeats. It is only ever read from start to
// end, next to the previous generation's index, which is sorted the same way.
//
// It is sorted in runs of bounded size and merged on disk, so memory does not
// grow with the store. A database table keyed by digest took one random page
// read and write per object and more than half of a build's time.
type referenceIndex struct {
	file     *os.File
	count    int64
	rawBytes int64
	// manifests holds the version of every manifest that was read.
	manifests map[string]storage.FileIdentity
}

const referenceRecordBytes = 40

type referenceRecord [referenceRecordBytes]byte

// referenceRunRecords bounds one sorted run to 40 MiB. Tests lower it.
var referenceRunRecords = 1 << 20

func (r *referenceRecord) digest() []byte  { return r[:32] }
func (r *referenceRecord) rawBytes() int64 { return int64(binary.BigEndian.Uint64(r[32:])) }

// buildReferenceIndex reads every manifest and keeps its files in directory,
// which the caller removes.
func buildReferenceIndex(ctx context.Context, storeDir string, directory string) (*referenceIndex, error) {
	index := &referenceIndex{manifests: make(map[string]storage.FileIdentity)}
	sorter := &referenceSorter{directory: directory}
	defer sorter.close()
	err := fold.WalkManifestPaths(storeDir, func(path string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, err := recoveryManifestName(storeDir, path)
		if err != nil {
			return err
		}
		// Taken before the read: a manifest replaced meanwhile no longer has
		// this identity and is proven from its bytes instead.
		index.manifests[name], err = storage.IdentifyFile(path)
		if err != nil {
			return err
		}
		manifest, err := fold.LoadManifestPath(path)
		if err != nil {
			return err
		}
		for _, part := range manifest.Parts {
			if err := sorter.add(part.Object); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read manifests for pack build: %w", err)
	}
	if err := sorter.merge(ctx, index); err != nil {
		return nil, err
	}
	return index, nil
}

func (r *referenceIndex) Close() error { return r.file.Close() }

// referenceRows reads a referenceIndex from its start.
type referenceRows struct {
	ctx    context.Context
	reader *bufio.Reader
	record referenceRecord
	left   int64
	read   int64
	err    error
}

func (r *referenceIndex) rows(ctx context.Context) *referenceRows {
	return &referenceRows{ctx: ctx, left: r.count, reader: bufio.NewReaderSize(io.NewSectionReader(r.file, 0, r.count*referenceRecordBytes), 1<<20)}
}

func (r *referenceRows) Next() bool {
	if r.err != nil || r.left == 0 {
		return false
	}
	if r.read&1023 == 0 {
		if r.err = r.ctx.Err(); r.err != nil {
			return false
		}
	}
	if _, r.err = io.ReadFull(r.reader, r.record[:]); r.err != nil {
		return false
	}
	r.left--
	r.read++
	return true
}

func (r *referenceRows) Ref() fold.ObjectRef {
	return fold.ObjectRef{SHA256: hex.EncodeToString(r.record.digest()), RawBytes: r.record.rawBytes()}
}

func (r *referenceRows) Err() error { return r.err }

type referenceSorter struct {
	directory string
	buffer    []referenceRecord
	runs      []*os.File
}

func (s *referenceSorter) add(ref fold.ObjectRef) error {
	digest, err := decodeDigest(ref.SHA256)
	if err != nil {
		return err
	}
	if ref.RawBytes < 0 {
		return fmt.Errorf("object %s has a negative length", ref.SHA256)
	}
	var record referenceRecord
	copy(record[:32], digest[:])
	binary.BigEndian.PutUint64(record[32:], uint64(ref.RawBytes))
	if s.buffer = append(s.buffer, record); len(s.buffer) < referenceRunRecords {
		return nil
	}
	// Forks repeat most of their objects: a run is often mostly duplicates,
	// so it is written only once enough distinct objects are left.
	s.sortBuffer()
	if len(s.buffer) < referenceRunRecords/2 {
		return nil
	}
	return s.spill()
}

func (s *referenceSorter) sortBuffer() {
	slices.SortFunc(s.buffer, func(a, b referenceRecord) int { return bytes.Compare(a[:], b[:]) })
	s.buffer = slices.Compact(s.buffer)
}

func (s *referenceSorter) spill() error {
	file, err := os.OpenFile(filepath.Join(s.directory, fmt.Sprintf("run-%d", len(s.runs))), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	s.runs = append(s.runs, file)
	writer := bufio.NewWriterSize(file, 1<<20)
	for index := range s.buffer {
		if _, err := writer.Write(s.buffer[index][:]); err != nil {
			return err
		}
	}
	s.buffer = s.buffer[:0]
	return writer.Flush()
}

func (s *referenceSorter) close() {
	for _, run := range s.runs {
		_ = run.Close()
	}
}

type referenceRun struct {
	reader io.Reader
	record referenceRecord
}

type referenceHeap []*referenceRun

func (h referenceHeap) Len() int { return len(h) }
func (h referenceHeap) Less(i, j int) bool {
	return bytes.Compare(h[i].record[:], h[j].record[:]) < 0
}
func (h referenceHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *referenceHeap) Push(x any)   { *h = append(*h, x.(*referenceRun)) }
func (h *referenceHeap) Pop() any {
	last := (*h)[len(*h)-1]
	*h = (*h)[:len(*h)-1]
	return last
}

func (s *referenceSorter) merge(ctx context.Context, index *referenceIndex) (runErr error) {
	s.sortBuffer()
	runs := make(referenceHeap, 0, len(s.runs)+1)
	open := func(reader io.Reader) error {
		run := &referenceRun{reader: reader}
		if _, err := io.ReadFull(reader, run.record[:]); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		runs = append(runs, run)
		return nil
	}
	for _, file := range s.runs {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := open(bufio.NewReaderSize(file, 1<<20)); err != nil {
			return err
		}
	}
	if err := open(&referenceBufferReader{records: s.buffer}); err != nil {
		return err
	}
	heap.Init(&runs)
	file, err := os.OpenFile(filepath.Join(s.directory, "references"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if runErr != nil {
			_ = file.Close()
		}
	}()
	writer := bufio.NewWriterSize(file, 1<<20)
	var previous referenceRecord
	var conflicts, seen int64
	for len(runs) != 0 {
		if seen&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		seen++
		run := runs[0]
		switch {
		case index.count != 0 && run.record == previous:
		case index.count != 0 && bytes.Equal(run.record.digest(), previous.digest()):
			conflicts++
		default:
			previous = run.record
			index.count++
			index.rawBytes += previous.rawBytes()
			if index.rawBytes < 0 {
				return errors.New("referenced object byte count overflows")
			}
			if _, err := writer.Write(previous[:]); err != nil {
				return err
			}
		}
		if _, err := io.ReadFull(run.reader, run.record[:]); errors.Is(err, io.EOF) {
			heap.Pop(&runs)
		} else if err != nil {
			return err
		} else {
			heap.Fix(&runs, 0)
		}
	}
	if conflicts != 0 {
		return fmt.Errorf("%d object digest(s) have conflicting raw lengths", conflicts)
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	s.buffer = nil
	index.file = file
	return nil
}

// referenceBufferReader hands out the last run, which never left memory.
type referenceBufferReader struct {
	records []referenceRecord
	next    int
}

func (r *referenceBufferReader) Read(target []byte) (int, error) {
	if r.next == len(r.records) {
		return 0, io.EOF
	}
	r.next++
	return copy(target, r.records[r.next-1][:]), nil
}

// previousObjects looks up ascending digests in a generation. Both lists are
// sorted, so it reads the old index once from start to end instead of
// searching it for every object.
type previousObjects struct {
	resolver *Resolver
	objects  *indexV3Window
	blocks   *indexV3Window
	position int64
}

func newPreviousObjects(resolver *Resolver) *previousObjects {
	p := &previousObjects{resolver: resolver}
	if resolver != nil && resolver.v3 != nil {
		p.objects = newIndexV3Window(resolver.v3.objects, objectV3RecordBytes, resolver.v3.meta.ObjectCount)
		p.blocks = newIndexV3Window(resolver.v3.blocks, blockV3RecordBytes, resolver.v3.meta.BlockCount)
	}
	return p
}

func (p *previousObjects) lookup(digest string) (Object, bool, error) {
	if p.resolver == nil {
		return Object{}, false, nil
	}
	if p.objects == nil {
		return p.resolver.lookupObject(digest)
	}
	want, err := decodeDigest(digest)
	if err != nil {
		return Object{}, false, err
	}
	for ; p.position < p.resolver.v3.meta.ObjectCount; p.position++ {
		data, err := p.objects.record(p.position)
		if err != nil {
			return Object{}, false, err
		}
		order := bytes.Compare(data[:32], want[:])
		if order < 0 {
			continue
		}
		if order > 0 {
			break
		}
		object, err := p.resolver.v3.expandObjectFrom(decodeObjectV3(data), p.blocks.record)
		return object, err == nil, err
	}
	return Object{}, false, nil
}
