package pack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/storage"
)

// A pack file is never edited after it is written, and a new generation links
// the old files instead of copying them. A generation proof records which
// files of the current generation were already read back and matched their
// digests, so a folding cycle reads only what it added. Without it every step
// of every cycle read the whole store again, about eighteen times per cycle,
// to add a handful of files.
//
// An entry counts only while its file is unchanged (storage.FileIdentity).
// Anything else, a missing or unreadable proof included, is read back in full,
// so losing the file costs time and never safety. `pack doctor` and `doctor`
// ignore the proof and always read everything. ScrubProven rereads the files
// that were checked longest ago, a little per cycle, to catch disk decay.
type generationProof struct {
	Version    int                       `json:"version"`
	Generation string                    `json:"generation"`
	Index      map[string]provenFile     `json:"index"`
	Packs      map[string]provenFile     `json:"packs"`
	Manifests  map[string]provenManifest `json:"manifests"`

	// incomplete is set when a file of the generation could not be proven.
	incomplete bool
}

type provenFile struct {
	Identity   storage.FileIdentity `json:"identity"`
	SHA256     string               `json:"sha256"`
	VerifiedAt int64                `json:"verified_at"`
}

// provenManifest is a manifest whose source was rebuilt from its objects and
// matched. Objects are named by their digest, so the result also holds for
// any later generation that carries the same objects.
type provenManifest struct {
	Identity     storage.FileIdentity `json:"identity"`
	SHA256       string               `json:"sha256"`
	SessionID    string               `json:"session_id"`
	SourceBytes  int64                `json:"source_bytes"`
	SourceSHA256 string               `json:"source_sha256"`
}

const (
	generationProofVersion = 1
	proofTemporaryPrefix   = ".pack-proof-"
)

// proofSaveInterval bounds the work an interrupted first proof loses.
const proofSaveInterval = 10 * time.Second

var indexV3Files = []string{indexV3MetaFilename, indexV3ObjectsFile, indexV3BlocksFile}

// For tests: called for every object read back, and before a pack file whose
// objects all matched is recorded.
var (
	objectVerified func(string)
	packSettling   func(string)
)

func generationProofPath(storeDir string) string {
	return filepath.Join(filepath.Clean(storeDir), "service", "cache", "pack-proof.json")
}

func newGenerationProof(generation string) *generationProof {
	return &generationProof{
		Version: generationProofVersion, Generation: generation,
		Index: make(map[string]provenFile), Packs: make(map[string]provenFile), Manifests: make(map[string]provenManifest),
	}
}

// loadGenerationProof returns what is still proven about generation: entries
// whose files changed since are dropped, and an index that changed drops
// everything, because the index says which objects there are and where.
func loadGenerationProof(storeDir string, generation string) *generationProof {
	empty := newGenerationProof(generation)
	data, err := os.ReadFile(generationProofPath(storeDir))
	if err != nil {
		return empty
	}
	proof := newGenerationProof(generation)
	if json.Unmarshal(data, proof) != nil || proof.Version != generationProofVersion || proof.Generation != generation {
		return empty
	}
	directory := filepath.Join(filepath.Clean(storeDir), "packs", generation)
	unchanged := func(path string, identity storage.FileIdentity) bool {
		current, err := storage.IdentifyFile(path)
		return err == nil && current == identity
	}
	for path, manifest := range proof.Manifests {
		if !safeRecoveryPath(path) || !unchanged(filepath.Join(storeDir, filepath.FromSlash(path)), manifest.Identity) {
			delete(proof.Manifests, path)
		}
	}
	for _, name := range indexV3Files {
		if file, ok := proof.Index[name]; !ok || !unchanged(filepath.Join(directory, name), file.Identity) {
			return empty
		}
	}
	for name, file := range proof.Packs {
		if filepath.Base(name) != name || !unchanged(filepath.Join(directory, name), file.Identity) {
			delete(proof.Packs, name)
		}
	}
	return proof
}

// save keeps the proof for later processes. It is only a cache: after a
// failure the next proof reads more. A proof that no longer vouches for a file
// must not leave the older one that does, so a failed save removes that.
func (p *generationProof) save(storeDir string) {
	path := generationProofPath(storeDir)
	if err := p.write(path); err != nil {
		_ = os.Remove(path)
	}
}

func (p *generationProof) write(path string) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), proofTemporaryPrefix+"*.tmp")
	if err != nil {
		return err
	}
	_, writeErr := temporary.Write(data)
	if err := errors.Join(writeErr, temporary.Close()); err != nil {
		_ = os.Remove(temporary.Name())
		return err
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		_ = os.Remove(temporary.Name())
		return err
	}
	return nil
}

// verifyObject reads one object back and compares it with its digest.
func verifyObject(ctx context.Context, resolver *Resolver, object Object, buffer []byte) error {
	if objectVerified != nil {
		objectVerified(object.SHA256)
	}
	hasher := sha256.New()
	stream := &objectStream{ctx: ctx, resolver: resolver, ref: fold.ObjectRef{SHA256: object.SHA256, RawBytes: object.RawBytes}, object: object}
	written, err := io.CopyBuffer(hasher, stream, buffer)
	if err := errors.Join(err, stream.Close()); err != nil {
		return err
	}
	if written != object.RawBytes || hex.EncodeToString(hasher.Sum(nil)) != object.SHA256 {
		return fmt.Errorf("object reconstruction mismatch at %d of %d bytes", written, object.RawBytes)
	}
	return nil
}

// sortByPackOffset orders a bounded batch of objects the way they lie on disk.
func sortByPackOffset(batch []Object) {
	sort.Slice(batch, func(i, j int) bool {
		if len(batch[i].Blocks) == 0 || len(batch[j].Blocks) == 0 {
			if len(batch[i].Blocks) != len(batch[j].Blocks) {
				return len(batch[i].Blocks) == 0
			}
			return batch[i].SHA256 < batch[j].SHA256
		}
		a, b := batch[i].Blocks[0], batch[j].Blocks[0]
		if a.Pack != b.Pack {
			return a.Pack < b.Pack
		}
		return a.PackOffset < b.PackOffset
	})
}

// ProveCurrent is Doctor for the maintenance steps of a folding cycle: it
// reads back only what no earlier step proved. It keeps what it proved as it
// goes, so an interrupted run continues where it stopped.
func ProveCurrent(ctx context.Context, storeDir string) (DoctorResult, error) {
	result, _, err := proveCurrent(ctx, storeDir)
	return result, err
}

func proveCurrent(ctx context.Context, storeDir string) (DoctorResult, *generationProof, error) {
	resolver, err := Open(storeDir, OpenOptions{CacheBytes: -1})
	if err != nil {
		bootstrap, bootstrapErr := IsBootstrapStore(storeDir)
		if bootstrapErr != nil {
			return DoctorResult{}, nil, bootstrapErr
		}
		if bootstrap {
			return DoctorResult{}, nil, nil
		}
		return DoctorResult{IssueCount: 1, Issues: []DoctorIssue{{Message: err.Error()}}}, nil, nil
	}
	defer resolver.Close()
	proof := loadGenerationProof(storeDir, resolver.Generation())
	result := DoctorResult{Generation: resolver.Generation(), ObjectCount: resolver.ObjectCount()}
	saved := time.Now()
	changed := false
	checkpoint := func(force bool) {
		if !changed || (!force && time.Since(saved) < proofSaveInterval) {
			return
		}
		proof.save(storeDir)
		saved, changed = time.Now(), false
	}
	defer checkpoint(true)
	if resolver.v3 == nil {
		report, err := Doctor(ctx, storeDir)
		return report, nil, err
	}
	directory := filepath.Join(filepath.Clean(storeDir), "packs", resolver.Generation())
	recorded := &recordedDigests{directory: directory}
	unproven := func(name string, err error) {
		proof.incomplete = true
		result.Issues = append(result.Issues, DoctorIssue{Message: fmt.Sprintf("pack file %s: %v", name, err)})
	}
	if len(proof.Index) == 0 {
		index := make(map[string]provenFile, len(indexV3Files))
		for _, name := range indexV3Files {
			file, err := recorded.identify(ctx, name, nil)
			if ctx.Err() != nil {
				return DoctorResult{}, nil, ctx.Err()
			}
			if err != nil {
				unproven(name, err)
				continue
			}
			index[name] = file
		}
		if !proof.incomplete {
			proof.Index = index
			changed = true
		}
	}
	if err := proveObjects(ctx, resolver, recorded, proof, &result, unproven, func() { changed = true; checkpoint(false) }); err != nil {
		return DoctorResult{}, nil, err
	}
	live := make(map[string]bool)
	err = fold.WalkManifestPaths(storeDir, func(path string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, err := recoveryManifestName(storeDir, path)
		if err != nil {
			return err
		}
		live[name] = true
		result.ManifestCount++
		if _, ok := proof.Manifests[name]; ok {
			result.VerifiedManifestCount++
			return nil
		}
		proven, err := proveManifest(ctx, resolver, path)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
				// Withdrawn since the directory was listed: nothing needs it.
				delete(live, name)
				result.ManifestCount--
				return nil
			}
			result.Issues = append(result.Issues, DoctorIssue{Message: fmt.Sprintf("manifest %s: %v", path, err)})
			return nil
		}
		proof.Manifests[name] = proven
		result.VerifiedManifestCount++
		changed = true
		checkpoint(false)
		return nil
	})
	if err != nil {
		return DoctorResult{}, nil, err
	}
	for name := range proof.Manifests {
		if !live[name] {
			delete(proof.Manifests, name)
			changed = true
		}
	}
	result.IssueCount = len(result.Issues)
	return result, proof, nil
}

// recordedDigests holds what the build that wrote a generation recorded about
// its files. Without it a file damaged between reading its objects and hashing
// it would be recorded with the digest of the damage.
type recordedDigests struct {
	directory string
	loaded    bool
	digests   map[string]string
	err       error
}

func (r *recordedDigests) load() error {
	if r.loaded {
		return r.err
	}
	r.loaded = true
	catalog, err := ReadRecoveryCatalog(r.directory)
	if errors.Is(err, os.ErrNotExist) {
		// Older generations have no archive.
		return nil
	}
	if err != nil {
		r.err = err
		return err
	}
	r.digests = make(map[string]string, len(catalog.Files)+len(catalog.PackFiles))
	for _, file := range append(append([]RecoveryFile(nil), catalog.Files...), catalog.PackFiles...) {
		r.digests[file.Path] = file.SHA256
	}
	return nil
}

// identify hashes a file of the generation, compares it with its record and,
// if known is set, with the version whose objects were read back.
func (r *recordedDigests) identify(ctx context.Context, name string, known *storage.FileIdentity) (provenFile, error) {
	if err := r.load(); err != nil {
		return provenFile{}, err
	}
	path := filepath.Join(r.directory, name)
	before, err := storage.IdentifyFile(path)
	if err != nil {
		return provenFile{}, err
	}
	if known != nil && before != *known {
		return provenFile{}, fmt.Errorf("%s changed while its objects were read", path)
	}
	digest, err := recoveryFileIdentityContext(ctx, name, path)
	if err != nil {
		return provenFile{}, err
	}
	after, err := storage.IdentifyFile(path)
	if err != nil {
		return provenFile{}, err
	}
	if before != after || digest.Bytes != after.Size {
		return provenFile{}, fmt.Errorf("%s changed while it was read", path)
	}
	if want, ok := r.digests[name]; r.digests != nil && (!ok || want != digest.SHA256) {
		return provenFile{}, errors.New("contents do not match the generation's recovery record")
	}
	return provenFile{Identity: after, SHA256: digest.SHA256, VerifiedAt: time.Now().Unix()}, nil
}

func recoveryManifestName(storeDir string, path string) (string, error) {
	relative, err := filepath.Rel(filepath.Clean(storeDir), path)
	name := filepath.ToSlash(relative)
	if err != nil || !safeRecoveryPath(name) {
		return "", fmt.Errorf("unsafe recovery manifest path %q", path)
	}
	return name, nil
}

// proveManifest rebuilds one manifest's source through reader. The identity,
// the digest and the decoded manifest all come from the same bytes.
func proveManifest(ctx context.Context, reader fold.ObjectReader, path string) (provenManifest, error) {
	before, err := storage.IdentifyFile(path)
	if err != nil {
		return provenManifest{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return provenManifest{}, fmt.Errorf("read fold manifest: %w", err)
	}
	manifest, err := fold.DecodeManifest(data)
	if err != nil {
		return provenManifest{}, err
	}
	if err := fold.VerifyManifest(ctx, reader, manifest); err != nil {
		return provenManifest{}, err
	}
	after, err := storage.IdentifyFile(path)
	if err != nil {
		return provenManifest{}, err
	}
	if before != after || after.Size != int64(len(data)) {
		return provenManifest{}, fmt.Errorf("manifest %s changed while it was verified", path)
	}
	digest := sha256.Sum256(data)
	return provenManifest{
		Identity: after, SHA256: hex.EncodeToString(digest[:]), SessionID: manifest.Session.ID,
		SourceBytes: manifest.Source.Bytes, SourceSHA256: manifest.Source.SHA256,
	}, nil
}

// proveObjects reads back the objects of every pack the proof does not cover,
// pack by pack, and records a pack once every object that touches it matched.
func proveObjects(ctx context.Context, resolver *Resolver, recorded *recordedDigests, proof *generationProof, result *DoctorResult, unproven func(string, error), proved func()) error {
	index := resolver.v3
	pending := make([]bool, len(index.meta.Packs))
	versions := make([]storage.FileIdentity, len(index.meta.Packs))
	open := 0
	for position, name := range index.meta.Packs {
		if _, ok := proof.Packs[name]; !ok {
			version, err := storage.IdentifyFile(filepath.Join(recorded.directory, name))
			if err != nil {
				return err
			}
			versions[position] = version
			pending[position] = true
			open++
		}
	}
	if open == 0 {
		result.VerifiedCount = result.ObjectCount
		return nil
	}
	// An object is read with the first open pack it touches. remaining counts,
	// per pack, the objects still to be read before the pack is proven.
	queue := make([][]uint32, len(pending))
	remaining := make([]int64, len(pending))
	failed := make([]bool, len(pending))
	touched := make([]int, 0, 4)
	err := index.eachObject(ctx, func(position int64, packs []uint32) error {
		touched = touched[:0]
		for _, pack := range packs {
			if pending[pack] {
				touched = append(touched, int(pack))
			}
		}
		if len(touched) == 0 {
			result.VerifiedCount++
			return nil
		}
		queue[touched[0]] = append(queue[touched[0]], uint32(position))
		for _, pack := range touched {
			remaining[pack]++
		}
		return nil
	})
	if err != nil {
		return err
	}
	position := make(map[string]int, len(index.meta.Packs))
	for number, name := range index.meta.Packs {
		position[name] = number
	}
	settle := func(pack int) error {
		if !pending[pack] || remaining[pack] != 0 || failed[pack] {
			return nil
		}
		name := index.meta.Packs[pack]
		if packSettling != nil {
			packSettling(name)
		}
		file, err := recorded.identify(ctx, name, &versions[pack])
		if ctx.Err() != nil {
			return ctx.Err()
		}
		pending[pack] = false
		if err != nil {
			unproven(name, err)
			return nil
		}
		proof.Packs[name] = file
		proved()
		return nil
	}
	buffer := make([]byte, 128<<10)
	for pack := range queue {
		for start := 0; start < len(queue[pack]); start += 256 {
			batch := make([]Object, 0, 256)
			for _, at := range queue[pack][start:min(start+256, len(queue[pack]))] {
				object, err := index.objectAt(int64(at))
				if err != nil {
					return err
				}
				batch = append(batch, object)
			}
			sortByPackOffset(batch)
			for _, object := range batch {
				if err := ctx.Err(); err != nil {
					return err
				}
				err := verifyObject(ctx, resolver, object, buffer)
				if err != nil && ctx.Err() != nil {
					return ctx.Err()
				}
				if err != nil {
					result.Issues = append(result.Issues, DoctorIssue{ObjectSHA256: object.SHA256, Message: err.Error()})
				} else {
					result.VerifiedCount++
				}
				touched = touched[:0]
				for _, block := range object.Blocks {
					number := position[block.Pack]
					if !pending[number] || slices.Contains(touched, number) {
						continue
					}
					touched = append(touched, number)
					remaining[number]--
					failed[number] = failed[number] || err != nil
					proof.incomplete = proof.incomplete || err != nil
				}
			}
		}
		queue[pack] = nil
		for number := range pending {
			if err := settle(number); err != nil {
				return err
			}
		}
	}
	return nil
}

// eachObject visits every object position with the packs its blocks lie in,
// each pack once, in block order.
func (i *indexV3) eachObject(ctx context.Context, visit func(position int64, packs []uint32) error) error {
	if i.meta.ObjectCount > int64(^uint32(0)) {
		return errors.New("pack object count exceeds the proof's limit")
	}
	objects := newIndexV3Window(i.objects, objectV3RecordBytes, i.meta.ObjectCount)
	blocks := newIndexV3Window(i.blocks, blockV3RecordBytes, i.meta.BlockCount)
	packs := make([]uint32, 0, 4)
	for position := int64(0); position < i.meta.ObjectCount; position++ {
		if position&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		data, err := objects.record(position)
		if err != nil {
			return err
		}
		record := decodeObjectV3(data)
		packs = packs[:0]
		for offset := int64(0); offset < int64(record.BlockCount); offset++ {
			data, err := blocks.record(record.FirstBlock + offset)
			if err != nil {
				return err
			}
			pack := decodeBlockV3(data).PackIndex
			if int(pack) >= len(i.meta.Packs) {
				return errors.New("pack v3 block names an unknown pack")
			}
			if !slices.Contains(packs, pack) {
				packs = append(packs, pack)
			}
		}
		if err := visit(position, packs); err != nil {
			return err
		}
	}
	return nil
}

// proofBase is what a build carries over from the generation it extends.
type proofBase struct {
	previous *Resolver
	proof    *generationProof
	// linked maps the new name of each hard-linked pack file to its name in
	// the previous generation.
	linked map[string]string
	// indexed holds the version of every manifest the reference index was
	// built from: the new generation carries all of their objects.
	indexed map[string]storage.FileIdentity
}

// packFile returns the proven identity of a pack file the build linked.
func (b *proofBase) packFile(name string, path string) (provenFile, bool) {
	if b == nil || b.proof == nil {
		return provenFile{}, false
	}
	previous, ok := b.linked[name]
	if !ok {
		return provenFile{}, false
	}
	file, ok := b.proof.Packs[previous]
	if !ok {
		return provenFile{}, false
	}
	identity, err := storage.IdentifyFile(path)
	return file, err == nil && identity == file.Identity
}

// manifest returns the proven manifest at path if the new generation was built
// from exactly this version of it.
func (b *proofBase) manifest(name string, path string) (provenManifest, bool) {
	if b == nil || b.proof == nil {
		return provenManifest{}, false
	}
	proven, ok := b.proof.Manifests[name]
	if !ok || b.indexed[name] != proven.Identity {
		return provenManifest{}, false
	}
	identity, err := storage.IdentifyFile(path)
	return proven, err == nil && identity == proven.Identity
}

// verifyCandidate reads back every object of a new generation, except those
// whose index entry repeats the previous generation's and whose blocks all lie
// in linked pack files that were already proven. Both indexes are sorted by
// digest, so the comparison is one sequential pass.
func verifyCandidate(ctx context.Context, directory string, base *proofBase) error {
	if base == nil || base.previous == nil || base.previous.v3 == nil || base.proof == nil || len(base.proof.Packs) == 0 {
		return verifyGeneration(ctx, directory)
	}
	resolver, err := openGeneration(directory, 0, false)
	if err != nil {
		return err
	}
	defer resolver.Close()
	next, previous := resolver.v3, base.previous.v3
	if next == nil {
		return verifyGeneration(ctx, directory)
	}
	previousNumber := make(map[string]uint32, len(previous.meta.Packs))
	for number, name := range previous.meta.Packs {
		previousNumber[name] = uint32(number)
	}
	// carried maps a pack number of the new index to the previous one.
	carried := make([]int64, len(next.meta.Packs))
	for number, name := range next.meta.Packs {
		carried[number] = -1
		if _, ok := base.packFile(name, filepath.Join(directory, name)); ok {
			carried[number] = int64(previousNumber[base.linked[name]])
		}
	}
	nextObjects := newIndexV3Window(next.objects, objectV3RecordBytes, next.meta.ObjectCount)
	nextBlocks := newIndexV3Window(next.blocks, blockV3RecordBytes, next.meta.BlockCount)
	previousObjects := newIndexV3Window(previous.objects, objectV3RecordBytes, previous.meta.ObjectCount)
	previousBlocks := newIndexV3Window(previous.blocks, blockV3RecordBytes, previous.meta.BlockCount)
	buffer := make([]byte, 128<<10)
	batch := make([]Object, 0, 256)
	flush := func() error {
		sortByPackOffset(batch)
		for _, object := range batch {
			if err := verifyObject(ctx, resolver, object, buffer); err != nil {
				return fmt.Errorf("packed object %s verification failed: %w", object.SHA256, err)
			}
		}
		batch = batch[:0]
		return nil
	}
	old := int64(0)
	for position := int64(0); position < next.meta.ObjectCount; position++ {
		if position&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		data, err := nextObjects.record(position)
		if err != nil {
			return err
		}
		record := decodeObjectV3(data)
		var matched *objectV3Record
		for old < previous.meta.ObjectCount {
			data, err := previousObjects.record(old)
			if err != nil {
				return err
			}
			order := bytes.Compare(data[:32], record.Digest[:])
			if order < 0 {
				old++
				continue
			}
			if order == 0 {
				value := decodeObjectV3(data)
				matched = &value
			}
			break
		}
		same := false
		if matched != nil {
			same, err = sameObjectRecord(record, *matched, nextBlocks, previousBlocks, carried)
			if err != nil {
				return err
			}
		}
		if same {
			continue
		}
		object, err := next.expandObject(record)
		if err != nil {
			return err
		}
		if batch = append(batch, object); len(batch) == cap(batch) {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

func sameObjectRecord(next, previous objectV3Record, nextBlocks, previousBlocks *indexV3Window, carried []int64) (bool, error) {
	if next.RawBytes != previous.RawBytes || next.BlockCount != previous.BlockCount {
		return false, nil
	}
	for offset := int64(0); offset < int64(next.BlockCount); offset++ {
		a, err := nextBlocks.record(next.FirstBlock + offset)
		if err != nil {
			return false, err
		}
		b, err := previousBlocks.record(previous.FirstBlock + offset)
		if err != nil {
			return false, err
		}
		left, right := decodeBlockV3(a), decodeBlockV3(b)
		if int(left.PackIndex) >= len(carried) || carried[left.PackIndex] != int64(right.PackIndex) {
			return false, nil
		}
		left.PackIndex = right.PackIndex
		if left != right {
			return false, nil
		}
	}
	return true, nil
}

// ScrubProven rereads the pack files that were checked longest ago, at most
// budget bytes of those older than age, and reports a file whose bytes no
// longer match. A failed file loses its proof, so the next proof reads its
// objects one by one and names the damaged ones.
func ScrubProven(ctx context.Context, storeDir string, age time.Duration, budget int64) (int64, error) {
	generation, err := CurrentGeneration(storeDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	proof := loadGenerationProof(storeDir, generation)
	names := make([]string, 0, len(proof.Packs))
	cutoff := time.Now().Add(-age).Unix()
	for name, file := range proof.Packs {
		if file.VerifiedAt <= cutoff {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return 0, nil
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := proof.Packs[names[i]], proof.Packs[names[j]]
		if a.VerifiedAt != b.VerifiedAt {
			return a.VerifiedAt < b.VerifiedAt
		}
		return names[i] < names[j]
	})
	root, err := openPackGenerationRoot(filepath.Join(filepath.Clean(storeDir), "packs", generation))
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var read int64
	var problems []error
	for _, name := range names {
		file := proof.Packs[name]
		if read != 0 && read+file.Identity.Size > budget {
			break
		}
		err := verifyRecoveryDiskFile(ctx, root, name, RecoveryFile{Path: name, Bytes: file.Identity.Size, SHA256: file.SHA256})
		if ctx.Err() != nil {
			// What was found so far still counts.
			problems = append(problems, ctx.Err())
			break
		}
		read += file.Identity.Size
		if err != nil {
			delete(proof.Packs, name)
			problems = append(problems, fmt.Errorf("pack doctor reported a changed pack file %s: %w", name, err))
			continue
		}
		file.VerifiedAt = time.Now().Unix()
		proof.Packs[name] = file
	}
	proof.save(storeDir)
	return read, errors.Join(problems...)
}

// candidateProof records a generation the build has fully verified. A linked
// file keeps the time it was last read; the others were read just now.
func candidateProof(directory string, meta indexV3Meta, catalog RecoveryCatalog, manifests map[string]provenManifest, base *proofBase) (*generationProof, error) {
	proof := newGenerationProof(meta.Generation)
	proof.Manifests = manifests
	digests := make(map[string]string, len(catalog.Files)+len(catalog.PackFiles))
	for _, file := range append(append([]RecoveryFile(nil), catalog.Files...), catalog.PackFiles...) {
		digests[file.Path] = file.SHA256
	}
	record := func(name string) (provenFile, error) {
		path := filepath.Join(directory, name)
		if file, ok := base.packFile(name, path); ok {
			return file, nil
		}
		identity, err := storage.IdentifyFile(path)
		return provenFile{Identity: identity, SHA256: digests[name], VerifiedAt: time.Now().Unix()}, err
	}
	for _, name := range indexV3Files {
		file, err := record(name)
		if err != nil {
			return nil, err
		}
		proof.Index[name] = file
	}
	for _, name := range meta.Packs {
		file, err := record(name)
		if err != nil {
			return nil, err
		}
		proof.Packs[name] = file
	}
	return proof, nil
}

// coversReferences checks that every managed session names a manifest this
// proof rebuilt, with exactly the bytes and source the session state records.
func (p *generationProof) coversReferences(storeDir string, references []storage.ManagedSessionReference) error {
	for _, reference := range references {
		name, err := recoveryManifestName(storeDir, filepath.Clean(reference.ManifestPath))
		if err != nil {
			return err
		}
		known, ok := p.Manifests[name]
		if !ok {
			return fmt.Errorf("managed session %s has no proven manifest", reference.SessionID)
		}
		identity, err := storage.IdentifyFile(reference.ManifestPath)
		if err != nil {
			return err
		}
		if identity != known.Identity || known.SHA256 != reference.ManifestSHA256 || known.SessionID != reference.SessionID ||
			known.SourceBytes != reference.BaseBytes || known.SourceSHA256 != reference.BaseSHA256 {
			return fmt.Errorf("managed session %s state does not match its current manifest", reference.SessionID)
		}
	}
	return nil
}

// knownDigests lists the digests of the current generation's proven pack
// files, which older generations share through hard links.
func knownDigests(storeDir string) map[storage.FileIdentity]string {
	generation, err := CurrentGeneration(storeDir)
	if err != nil {
		return nil
	}
	proof := loadGenerationProof(storeDir, generation)
	known := make(map[storage.FileIdentity]string, len(proof.Packs))
	for _, file := range proof.Packs {
		known[file.Identity] = file.SHA256
	}
	return known
}

// WithKnownDigests lets one maintenance pass hash each immutable store file at
// most once, and the files the current generation already proved not at all.
func WithKnownDigests(ctx context.Context, storeDir string) context.Context {
	return storage.WithDigestMemo(ctx, knownDigests(storeDir))
}
