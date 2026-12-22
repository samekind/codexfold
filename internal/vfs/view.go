package vfs

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sort"
	"sync"

	"github.com/samekind/codexfold/internal/fold"
)

// View serves a manifest's bytes. It keeps only what reading needs, 48 bytes
// a part (a part's raw size is the difference of its end offsets): every
// managed session holds one, and keeping the decoded manifest instead (its
// part kinds, JSON paths, hex digest strings and the slack of slices grown
// while decoding) took about 360 MB for 2.5 million parts on one machine.
type View struct {
	size   int64
	parts  []viewPart
	ends   []int64
	reader ObjectReader
}

type viewPart struct {
	digest [32]byte
	stored int64
}

func (v *View) partBytes(index int) int64 {
	if index == 0 {
		return v.ends[0]
	}
	return v.ends[index] - v.ends[index-1]
}

func (v *View) ref(index int) fold.ObjectRef {
	part := v.parts[index]
	return fold.ObjectRef{SHA256: hex.EncodeToString(part.digest[:]), RawBytes: v.partBytes(index), StoredBytes: part.stored}
}

func NewView(manifest fold.Manifest, reader ObjectReader) (*View, error) {
	if reader == nil {
		return nil, errors.New("virtual view object reader is required")
	}
	if !fold.SupportedManifest(manifest.Version, manifest.Kind) {
		return nil, fmt.Errorf("unsupported fold manifest version=%d kind=%q", manifest.Version, manifest.Kind)
	}
	view := &View{size: manifest.Source.Bytes, reader: reader, parts: make([]viewPart, len(manifest.Parts)), ends: make([]int64, len(manifest.Parts))}
	var total int64
	for index, part := range manifest.Parts {
		if !fold.SupportedPart(manifest.Version, part.Kind) {
			return nil, fmt.Errorf("manifest part %d has unsupported kind %q", index, part.Kind)
		}
		if len(part.Object.SHA256) != 64 || part.Object.RawBytes <= 0 {
			return nil, fmt.Errorf("manifest part %d has invalid object reference", index)
		}
		// Readers get the digest back re-encoded, so only a lowercase hex
		// digest, the form every writer produces, survives the round trip.
		if n, err := hex.Decode(view.parts[index].digest[:], []byte(part.Object.SHA256)); err != nil || n != 32 || hex.EncodeToString(view.parts[index].digest[:]) != part.Object.SHA256 {
			return nil, fmt.Errorf("manifest part %d has invalid object reference", index)
		}
		view.parts[index].stored = part.Object.StoredBytes
		if part.Object.RawBytes > int64(^uint64(0)>>1)-total {
			return nil, errors.New("manifest byte length overflows int64")
		}
		total += part.Object.RawBytes
		view.ends[index] = total
	}
	if total != manifest.Source.Bytes {
		return nil, fmt.Errorf("manifest parts total %d bytes, source records %d", total, manifest.Source.Bytes)
	}
	return view, nil
}

func (v *View) Size() int64 { return v.size }

const (
	parallelReadBytes   = 128 << 10
	parallelReadWorkers = 8
)

// ReadAt fills destination from offset. A large read decodes its parts on
// several cores: clients ask for a whole megabyte when they open a file, which
// is about ninety separately compressed parts.
func (v *View) ReadAt(ctx context.Context, destination []byte, offset int64) (int, error) {
	if offset < 0 || offset >= v.Size() || len(destination) < 2*parallelReadBytes {
		return v.readSerial(ctx, destination, offset)
	}
	length := min(int64(len(destination)), v.Size()-offset)
	workers := min(length/parallelReadBytes, parallelReadWorkers, int64(runtime.GOMAXPROCS(0)))
	// Each piece ends where a part does and never inside a run of equal parts,
	// so nothing is decoded twice.
	bounds := []int64{offset}
	for index := int64(1); index < workers; index++ {
		target := offset + length*index/workers
		part := sort.Search(len(v.ends), func(part int) bool { return v.ends[part] >= target })
		end := v.ends[part]
		if end > bounds[len(bounds)-1] && end < offset+length && v.parts[part].digest != v.parts[part+1].digest {
			bounds = append(bounds, end)
		}
	}
	bounds = append(bounds, offset+length)
	counts, failures := make([]int, len(bounds)-1), make([]error, len(bounds)-1)
	read := func(index int) {
		start, end := bounds[index], bounds[index+1]
		counts[index], failures[index] = v.readSerial(ctx, destination[start-offset:end-offset], start)
	}
	var group sync.WaitGroup
	for index := 1; index < len(counts); index++ {
		group.Go(func() { read(index) })
	}
	read(0)
	group.Wait()
	written := 0
	for index, count := range counts {
		written += count
		if int64(count) != bounds[index+1]-bounds[index] {
			return written, failures[index]
		}
	}
	if written < len(destination) {
		return written, io.EOF
	}
	return written, nil
}

func (v *View) readSerial(ctx context.Context, destination []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, errors.New("negative virtual read offset")
	}
	if len(destination) == 0 {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if offset >= v.Size() {
		return 0, io.EOF
	}
	partIndex := sort.Search(len(v.ends), func(index int) bool { return v.ends[index] > offset })
	if partIndex == len(v.ends) {
		return 0, fmt.Errorf("manifest has no part for offset %d", offset)
	}
	written := 0
	for written < len(destination) && offset < v.Size() {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		if partIndex == len(v.ends) {
			return written, fmt.Errorf("manifest has no part for offset %d", offset)
		}
		partStart := int64(0)
		if partIndex > 0 {
			partStart = v.ends[partIndex-1]
		}
		part := v.parts[partIndex]
		partBytes := v.partBytes(partIndex)
		inside := offset - partStart
		remaining := partBytes - inside
		need := len(destination) - written
		if int64(need) > remaining {
			need = int(remaining)
		}
		partDestinationStart := written
		n, err := v.reader.ReadAt(ctx, v.ref(partIndex), destination[written:written+need], inside)
		if n < 0 || n > need {
			return written, fmt.Errorf("object reader returned invalid byte count %d for request %d", n, need)
		}
		written += n
		offset += int64(n)
		if n != need {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return written, fmt.Errorf("read manifest part %d: %w", partIndex, err)
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return written, fmt.Errorf("read manifest part %d: %w", partIndex, err)
		}
		if inside == 0 && int64(need) == partBytes {
			source := destination[partDestinationStart : partDestinationStart+need]
			for written < len(destination) && partIndex+1 < len(v.parts) {
				if err := ctx.Err(); err != nil {
					return written, err
				}
				next := v.parts[partIndex+1]
				nextBytes := v.partBytes(partIndex + 1)
				if next.digest != part.digest || nextBytes != partBytes {
					break
				}
				repeatedBytes := len(destination) - written
				if int64(repeatedBytes) > nextBytes {
					repeatedBytes = int(nextBytes)
				}
				copy(destination[written:written+repeatedBytes], source[:repeatedBytes])
				written += repeatedBytes
				offset += int64(repeatedBytes)
				partIndex++
				if int64(repeatedBytes) < nextBytes {
					break
				}
			}
		}
		partIndex++
	}
	if written < len(destination) {
		return written, io.EOF
	}
	return written, nil
}
