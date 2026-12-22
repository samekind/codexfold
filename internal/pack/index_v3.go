package pack

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	indexV3Version      = 3
	indexV3Kind         = "pack-v3"
	indexV3MetaFilename = "index.meta.json"
	indexV3ObjectsFile  = "objects.idx"
	indexV3BlocksFile   = "blocks.idx"
	objectV3RecordBytes = 52
	blockV3RecordBytes  = 69
)

type indexV3Meta struct {
	Version     int      `json:"version"`
	Kind        string   `json:"kind"`
	Generation  string   `json:"generation"`
	CreatedAt   string   `json:"created_at"`
	BlockBytes  int64    `json:"block_bytes"`
	ObjectCount int64    `json:"object_count"`
	BlockCount  int64    `json:"block_count"`
	Packs       []string `json:"packs"`
}

type objectV3Record struct {
	Digest     [32]byte
	RawBytes   int64
	FirstBlock int64
	BlockCount uint32
}

type blockV3Record struct {
	PackIndex   uint32
	PackOffset  int64
	StoredBytes int64
	RawOffset   int64
	RawBytes    int64
	Digest      [32]byte
	Encoding    byte
}

type indexV3 struct {
	directory string
	meta      indexV3Meta
	objects   *os.File
	blocks    *os.File
	// samples holds the digest of every indexV3SampleStride-th object record,
	// collected while the index is validated, so a lookup reads one short run
	// of records instead of binary-searching the file (about 21 small reads).
	// Nil when the index was opened without validation.
	samples [][32]byte
	// A generation's index never changes, so what one read looked up serves
	// the next: a mounted file is read in many small pieces, each of which
	// otherwise looks its object up again.
	cacheMu sync.Mutex
	cached  map[[32]byte]*list.Element
	order   list.List
}

type cachedIndexV3Object struct {
	digest [32]byte
	object Object
}

const (
	// indexV3CachedObjects bounds the lookup cache, a few MiB.
	indexV3CachedObjects = 16384
	// indexV3SampleStride trades the sample table (32 bytes per stride
	// records) against the run one lookup reads (52 bytes per record).
	indexV3SampleStride = 64
	// indexV3BlockRecordsPerRead bounds one read of an object's block
	// records to about 70 KiB.
	indexV3BlockRecordsPerRead = 1024
	// indexV3ValidationChunk is the read size of the validation pass.
	indexV3ValidationChunk = 4 << 20
)

func openIndexV3(directory string) (*indexV3, error) {
	root, err := openPackGenerationRoot(directory)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return openIndexV3Root(filepath.Clean(directory), root)
}

func openIndexV3Root(directory string, root *os.Root) (*indexV3, error) {
	data, err := readPackGenerationFile(root, indexV3MetaFilename)
	if err != nil {
		return nil, err
	}
	var meta indexV3Meta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("decode pack v3 metadata: %w", err)
	}
	if err := validateIndexV3Meta(meta, filepath.Base(directory)); err != nil {
		return nil, err
	}
	objects, err := openPackGenerationFile(root, indexV3ObjectsFile)
	if err != nil {
		return nil, fmt.Errorf("open pack v3 object index: %w", err)
	}
	blocks, err := openPackGenerationFile(root, indexV3BlocksFile)
	if err != nil {
		_ = objects.Close()
		return nil, fmt.Errorf("open pack v3 block index: %w", err)
	}
	index := &indexV3{directory: directory, meta: meta, objects: objects, blocks: blocks}
	if err := index.validateSizes(); err != nil {
		_ = index.close()
		return nil, err
	}
	return index, nil
}

func validateIndexV3Meta(meta indexV3Meta, directoryName string) error {
	if meta.Version != indexV3Version || meta.Kind != indexV3Kind {
		return fmt.Errorf("unsupported pack v3 metadata version=%d kind=%q", meta.Version, meta.Kind)
	}
	if !safeGeneration(meta.Generation) || meta.BlockBytes <= 0 || meta.ObjectCount < 0 || meta.BlockCount < 0 {
		return errors.New("invalid pack v3 metadata")
	}
	if directoryName != meta.Generation && !strings.HasPrefix(directoryName, ".generation-") {
		return fmt.Errorf("pack index generation %q does not match directory %q", meta.Generation, directoryName)
	}
	seen := make(map[string]struct{}, len(meta.Packs))
	for _, name := range meta.Packs {
		if filepath.Base(name) != name || name == "." || name == ".." {
			return fmt.Errorf("unsafe pack filename %q", name)
		}
		if _, exists := seen[name]; exists {
			return fmt.Errorf("duplicate pack filename %q", name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

func (i *indexV3) validateSizes() error {
	objects, err := i.objects.Stat()
	if err != nil {
		return err
	}
	blocks, err := i.blocks.Stat()
	if err != nil {
		return err
	}
	if i.meta.ObjectCount > int64(^uint64(0)>>1)/objectV3RecordBytes || objects.Size() != i.meta.ObjectCount*objectV3RecordBytes {
		return errors.New("pack v3 object index size mismatch")
	}
	if i.meta.BlockCount > int64(^uint64(0)>>1)/blockV3RecordBytes || blocks.Size() != i.meta.BlockCount*blockV3RecordBytes {
		return errors.New("pack v3 block index size mismatch")
	}
	return nil
}

func (i *indexV3) lookup(digest string) (Object, bool, error) {
	want, err := decodeDigest(digest)
	if err != nil {
		return Object{}, false, err
	}
	return i.lookupDigest(want)
}

// lookupCached is lookup for the read path. The returned Object is shared
// with later lookups and must not be modified.
func (i *indexV3) lookupCached(digest string) (Object, bool, error) {
	want, err := decodeDigest(digest)
	if err != nil {
		return Object{}, false, err
	}
	i.cacheMu.Lock()
	if element, ok := i.cached[want]; ok {
		i.order.MoveToFront(element)
		object := element.Value.(*cachedIndexV3Object).object
		i.cacheMu.Unlock()
		return object, true, nil
	}
	i.cacheMu.Unlock()
	object, found, err := i.lookupDigest(want)
	if err != nil || !found {
		return object, found, err
	}
	i.cacheMu.Lock()
	i.rememberLocked(want, object)
	i.cacheMu.Unlock()
	return object, true, nil
}

func (i *indexV3) rememberLocked(digest [32]byte, object Object) {
	if element, ok := i.cached[digest]; ok {
		i.order.MoveToFront(element)
		return
	}
	if i.cached == nil {
		i.cached = make(map[[32]byte]*list.Element)
	}
	i.cached[digest] = i.order.PushFront(&cachedIndexV3Object{digest: digest, object: object})
	for i.order.Len() > indexV3CachedObjects {
		oldest := i.order.Back()
		i.order.Remove(oldest)
		delete(i.cached, oldest.Value.(*cachedIndexV3Object).digest)
	}
}

func (i *indexV3) lookupDigest(want [32]byte) (Object, bool, error) {
	position, found, err := i.findDigest(want)
	if err != nil || !found {
		return Object{}, false, err
	}
	record, err := i.readObjectRecord(position)
	if err != nil {
		return Object{}, false, err
	}
	object, err := i.expandObject(record)
	return object, err == nil, err
}

// findDigest returns the position of want in the sorted object index.
func (i *indexV3) findDigest(want [32]byte) (int64, bool, error) {
	if i.samples == nil {
		left, right := int64(0), i.meta.ObjectCount
		for left < right {
			middle := left + (right-left)/2
			record, err := i.readObjectRecord(middle)
			if err != nil {
				return 0, false, err
			}
			if bytes.Compare(record.Digest[:], want[:]) < 0 {
				left = middle + 1
			} else {
				right = middle
			}
		}
		if left >= i.meta.ObjectCount {
			return 0, false, nil
		}
		record, err := i.readObjectRecord(left)
		if err != nil {
			return 0, false, err
		}
		return left, record.Digest == want, nil
	}
	// samples[k] is the digest at k*stride. Every position up to (s-1)*stride
	// holds a smaller digest, and s*stride holds one at least as large, so the
	// first digest not below want lies in [lo, hi).
	s := sort.Search(len(i.samples), func(k int) bool { return bytes.Compare(i.samples[k][:], want[:]) >= 0 })
	lo, hi := int64(0), i.meta.ObjectCount
	if s > 0 {
		lo = int64(s-1)*indexV3SampleStride + 1
	}
	if s < len(i.samples) {
		hi = min(hi, int64(s)*indexV3SampleStride+1)
	}
	if lo >= hi {
		return 0, false, nil
	}
	run := make([]byte, (hi-lo)*objectV3RecordBytes)
	if _, err := i.objects.ReadAt(run, lo*objectV3RecordBytes); err != nil {
		return 0, false, err
	}
	count := int(hi - lo)
	inside := sort.Search(count, func(k int) bool {
		return bytes.Compare(run[k*objectV3RecordBytes:k*objectV3RecordBytes+32], want[:]) >= 0
	})
	if inside == count || !bytes.Equal(run[inside*objectV3RecordBytes:inside*objectV3RecordBytes+32], want[:]) {
		return 0, false, nil
	}
	return lo + int64(inside), true, nil
}

func (i *indexV3) objectAt(position int64) (Object, error) {
	record, err := i.readObjectRecord(position)
	if err != nil {
		return Object{}, err
	}
	return i.expandObject(record)
}

func (i *indexV3) readObjectRecord(position int64) (objectV3Record, error) {
	if position < 0 || position >= i.meta.ObjectCount {
		return objectV3Record{}, io.EOF
	}
	var data [objectV3RecordBytes]byte
	if _, err := i.objects.ReadAt(data[:], position*objectV3RecordBytes); err != nil {
		return objectV3Record{}, err
	}
	return decodeObjectV3(data[:]), nil
}

func decodeObjectV3(data []byte) objectV3Record {
	var record objectV3Record
	copy(record.Digest[:], data[:32])
	record.RawBytes = int64(binary.BigEndian.Uint64(data[32:40]))
	record.FirstBlock = int64(binary.BigEndian.Uint64(data[40:48]))
	record.BlockCount = binary.BigEndian.Uint32(data[48:52])
	return record
}

func (i *indexV3) expandObject(record objectV3Record) (Object, error) {
	// An object's block records are adjacent: read them in a few large reads
	// instead of one small read each.
	var records []byte
	var first int64
	last := record.FirstBlock + int64(record.BlockCount)
	return i.expandObjectFrom(record, func(position int64) ([]byte, error) {
		if inside := position - first; records == nil || inside >= int64(len(records))/blockV3RecordBytes {
			buffer := make([]byte, min(last-position, indexV3BlockRecordsPerRead)*blockV3RecordBytes)
			if _, err := i.blocks.ReadAt(buffer, position*blockV3RecordBytes); err != nil {
				return nil, err
			}
			records, first = buffer, position
		}
		inside := (position - first) * blockV3RecordBytes
		return records[inside : inside+blockV3RecordBytes], nil
	})
}

func (i *indexV3) expandObjectFrom(record objectV3Record, blockRecord func(int64) ([]byte, error)) (Object, error) {
	if record.RawBytes < 0 || record.FirstBlock < 0 || int64(record.BlockCount) > i.meta.BlockCount-record.FirstBlock {
		return Object{}, errors.New("invalid pack v3 object record")
	}
	object := Object{SHA256: hex.EncodeToString(record.Digest[:]), RawBytes: record.RawBytes, Blocks: make([]Block, 0, record.BlockCount)}
	var expectedOffset int64
	for offset := uint32(0); offset < record.BlockCount; offset++ {
		data, err := blockRecord(record.FirstBlock + int64(offset))
		if err != nil {
			return Object{}, err
		}
		block := decodeBlockV3(data)
		if int(block.PackIndex) >= len(i.meta.Packs) || block.PackOffset < 0 || block.StoredBytes <= 0 || block.RawBytes <= 0 || block.RawOffset != expectedOffset {
			return Object{}, fmt.Errorf("invalid pack v3 block for object %s", object.SHA256)
		}
		encoding := EncodingZstd
		if block.Encoding == 1 {
			encoding = EncodingRaw
		} else if block.Encoding != 0 {
			return Object{}, fmt.Errorf("invalid pack v3 block encoding %d", block.Encoding)
		}
		object.Blocks = append(object.Blocks, Block{Pack: i.meta.Packs[block.PackIndex], PackOffset: block.PackOffset, StoredBytes: block.StoredBytes, RawOffset: block.RawOffset, RawBytes: block.RawBytes, SHA256: hex.EncodeToString(block.Digest[:]), Encoding: encoding})
		expectedOffset += block.RawBytes
	}
	if expectedOffset != record.RawBytes {
		return Object{}, fmt.Errorf("object %s block bytes %d, want %d", object.SHA256, expectedOffset, record.RawBytes)
	}
	return object, nil
}

func decodeBlockV3(data []byte) blockV3Record {
	var record blockV3Record
	record.PackIndex = binary.BigEndian.Uint32(data[0:4])
	record.PackOffset = int64(binary.BigEndian.Uint64(data[4:12]))
	record.StoredBytes = int64(binary.BigEndian.Uint64(data[12:20]))
	record.RawOffset = int64(binary.BigEndian.Uint64(data[20:28]))
	record.RawBytes = int64(binary.BigEndian.Uint64(data[28:36]))
	copy(record.Digest[:], data[36:68])
	record.Encoding = data[68]
	return record
}

func encodeObjectV3(record objectV3Record) []byte {
	data := make([]byte, objectV3RecordBytes)
	copy(data[:32], record.Digest[:])
	binary.BigEndian.PutUint64(data[32:40], uint64(record.RawBytes))
	binary.BigEndian.PutUint64(data[40:48], uint64(record.FirstBlock))
	binary.BigEndian.PutUint32(data[48:52], record.BlockCount)
	return data
}

func encodeBlockV3(record blockV3Record) []byte {
	data := make([]byte, blockV3RecordBytes)
	binary.BigEndian.PutUint32(data[0:4], record.PackIndex)
	binary.BigEndian.PutUint64(data[4:12], uint64(record.PackOffset))
	binary.BigEndian.PutUint64(data[12:20], uint64(record.StoredBytes))
	binary.BigEndian.PutUint64(data[20:28], uint64(record.RawOffset))
	binary.BigEndian.PutUint64(data[28:36], uint64(record.RawBytes))
	copy(data[36:68], record.Digest[:])
	data[68] = record.Encoding
	return data
}

func decodeDigest(value string) ([32]byte, error) {
	var digest [32]byte
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != len(digest) {
		return digest, fmt.Errorf("invalid SHA-256 %q", value)
	}
	copy(digest[:], decoded)
	return digest, nil
}

func (i *indexV3) close() error {
	return errors.Join(i.objects.Close(), i.blocks.Close())
}

// indexV3Window serves fixed-size records of one index file from a large
// buffer, refilled when a record falls outside it.
type indexV3Window struct {
	file       *os.File
	recordSize int64
	count      int64
	buffer     []byte
	first      int64
	held       int64
}

func newIndexV3Window(file *os.File, recordSize, count int64) *indexV3Window {
	return &indexV3Window{file: file, recordSize: recordSize, count: count, buffer: make([]byte, indexV3ValidationChunk/recordSize*recordSize)}
}

func (w *indexV3Window) record(position int64) ([]byte, error) {
	if position < 0 || position >= w.count {
		return nil, io.EOF
	}
	if position < w.first || position >= w.first+w.held {
		held := min(int64(len(w.buffer))/w.recordSize, w.count-position)
		if _, err := w.file.ReadAt(w.buffer[:held*w.recordSize], position*w.recordSize); err != nil {
			return nil, err
		}
		w.first, w.held = position, held
	}
	inside := (position - w.first) * w.recordSize
	return w.buffer[inside : inside+w.recordSize], nil
}

// validate checks the whole index the way expanding every object would:
// digests strictly sorted, every object's blocks well formed, contiguous and
// inside their packs. It reads both files in large chunks and keeps the
// lookup samples on success.
func (i *indexV3) validate(packSizes map[string]int64) error {
	objects := newIndexV3Window(i.objects, objectV3RecordBytes, i.meta.ObjectCount)
	blocks := newIndexV3Window(i.blocks, blockV3RecordBytes, i.meta.BlockCount)
	samples := make([][32]byte, 0, (i.meta.ObjectCount+indexV3SampleStride-1)/indexV3SampleStride)
	var previous [32]byte
	for position := int64(0); position < i.meta.ObjectCount; position++ {
		data, err := objects.record(position)
		if err != nil {
			return err
		}
		record := decodeObjectV3(data)
		if position > 0 && bytes.Compare(previous[:], record.Digest[:]) >= 0 {
			return errors.New("pack v3 object index is not strictly sorted")
		}
		previous = record.Digest
		if position%indexV3SampleStride == 0 {
			samples = append(samples, record.Digest)
		}
		if record.RawBytes < 0 || record.FirstBlock < 0 || int64(record.BlockCount) > i.meta.BlockCount-record.FirstBlock {
			return errors.New("invalid pack v3 object record")
		}
		var expectedOffset int64
		for offset := uint32(0); offset < record.BlockCount; offset++ {
			data, err := blocks.record(record.FirstBlock + int64(offset))
			if err != nil {
				return err
			}
			block := decodeBlockV3(data)
			if int(block.PackIndex) >= len(i.meta.Packs) || block.PackOffset < 0 || block.StoredBytes <= 0 || block.RawBytes <= 0 || block.RawOffset != expectedOffset {
				return fmt.Errorf("invalid pack v3 block for object %s", hex.EncodeToString(record.Digest[:]))
			}
			if block.Encoding > 1 {
				return fmt.Errorf("invalid pack v3 block encoding %d", block.Encoding)
			}
			pack := i.meta.Packs[block.PackIndex]
			packSize, exists := packSizes[pack]
			if !exists {
				return fmt.Errorf("packed block %s:%d references unopened pack %s", hex.EncodeToString(record.Digest[:]), offset, pack)
			}
			if block.PackOffset > packSize || block.StoredBytes > packSize-block.PackOffset {
				return fmt.Errorf("packed block %s:%d exceeds %s size", hex.EncodeToString(record.Digest[:]), offset, pack)
			}
			expectedOffset += block.RawBytes
		}
		if expectedOffset != record.RawBytes {
			return fmt.Errorf("object %s block bytes %d, want %d", hex.EncodeToString(record.Digest[:]), expectedOffset, record.RawBytes)
		}
	}
	i.samples = samples
	return nil
}
