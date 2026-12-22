package pack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/storage"
)

type survivingObjectReader struct {
	loose  *fold.ObjectStore
	packed *Resolver
}

type generationRemovalGuard struct {
	storeDir   string
	storeID    string
	current    string
	objectLock *storage.OperationLock
	resolver   *Resolver
	reader     survivingObjectReader
	candidate  storage.GCCandidate
	proof      storage.ExactRemovalProof
	survival   *survivalProof
}

// survivalProof remembers the store state that the last full surviving-storage
// proof covered. That proof does not depend on which old generation is being
// removed, only on CURRENT, the manifests and the managed references, so every
// candidate of one collection pass can share it while those are unchanged.
type survivalProof struct {
	mu    sync.Mutex
	stamp string
}

func (p *survivalProof) covers(stamp string) bool {
	if p == nil || stamp == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stamp == stamp
}

func (p *survivalProof) remember(stamp string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.stamp = stamp
	p.mu.Unlock()
}

// survivalProofRuns counts full surviving-storage proofs, for tests.
var survivalProofRuns func()

func (r survivingObjectReader) OpenObject(ctx context.Context, ref fold.ObjectRef) (io.ReadCloser, error) {
	if r.loose.HasObject(ref) {
		return r.loose.OpenObject(ctx, ref)
	}
	return r.packed.OpenObject(ctx, ref)
}

func (r survivingObjectReader) HasObject(ref fold.ObjectRef) bool {
	return r.loose.HasObject(ref) || r.packed.HasObject(ref)
}

// AuthorizeGenerationRemoval proves that live manifests remain fully
// reconstructable from loose objects and the current pack while holding the
// object mutation lock through the caller's deletion.
func AuthorizeGenerationRemoval(ctx context.Context, storeDir string, candidate storage.GCCandidate) (storage.PackGenerationRemovalGuard, error) {
	return authorizeGenerationRemoval(ctx, storeDir, candidate, nil)
}

// NewGenerationRemovalAuthorizer authorizes the candidates of one collection
// pass, sharing a single surviving-storage proof among them while the store it
// covers stays unchanged. Each candidate still gets its own ownership, lease
// and exact-content checks.
//
// Removal does not wait for managed sessions to go idle. Every reader of a
// pack, a managed session included, opens CURRENT through a resolver that
// holds a lease on that generation until it closes, and a leased generation is
// never a candidate. Waiting for every session instead meant an old generation
// was never removed while Codex kept any folded thread open, and each
// enrollment cycle left another one behind.
func NewGenerationRemovalAuthorizer(storeDir string) func(context.Context, storage.GCCandidate) (storage.PackGenerationRemovalGuard, error) {
	proof := &survivalProof{}
	return func(ctx context.Context, candidate storage.GCCandidate) (storage.PackGenerationRemovalGuard, error) {
		return authorizeGenerationRemoval(ctx, storeDir, candidate, proof)
	}
}

func authorizeGenerationRemoval(ctx context.Context, storeDir string, candidate storage.GCCandidate, survival *survivalProof) (result storage.PackGenerationRemovalGuard, runErr error) {
	if candidate.Kind != storage.CandidatePackGeneration {
		return nil, errors.New("pack-generation authorization requires a pack candidate")
	}
	storeDir = filepath.Clean(storeDir)
	expectedRoot := filepath.Join(storeDir, "packs")
	if filepath.Dir(filepath.Clean(candidate.Path)) != expectedRoot || !safeGeneration(filepath.Base(candidate.Path)) {
		return nil, errors.New("pack-generation candidate is outside the pack store")
	}
	// Older generations may predate durable publication identities. They
	// cannot be deleted automatically, but must not block unrelated cleanup.
	// Malformed or mismatched identities still fail the full checks below.
	if _, err := os.Lstat(filepath.Join(candidate.Path, "published.json")); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	objectLock, err := storage.AcquireOperationLock(storeDir, "objects")
	if err != nil {
		return nil, fmt.Errorf("lock object store before pack cleanup: %w", err)
	}
	current, err := CurrentGeneration(storeDir)
	if err != nil {
		_ = objectLock.Close()
		return nil, fmt.Errorf("read current pack before cleanup: %w", err)
	}
	if filepath.Base(candidate.Path) == current {
		_ = objectLock.Close()
		return nil, errors.New("current pack generation cannot be removed")
	}
	storeIdentity, err := readPackStoreIdentity(expectedRoot)
	if err != nil {
		_ = objectLock.Close()
		return nil, fmt.Errorf("read durable pack store identity before cleanup: %w", err)
	}
	head, currentMarker, err := readPublicationHead(expectedRoot)
	if err != nil {
		_ = objectLock.Close()
		return nil, fmt.Errorf("read pack publication head before cleanup: %w", err)
	}
	if head.Generation != current {
		_ = objectLock.Close()
		return nil, fmt.Errorf("pack publication head %s differs from CURRENT %s", head.Generation, current)
	}
	if head.StoreID != storeIdentity.StoreID || currentMarker.StoreID != storeIdentity.StoreID {
		_ = objectLock.Close()
		return nil, errors.New("authoritative pack publication is not bound to the durable store identity")
	}
	if _, found, err := findPublishedSuccessor(expectedRoot, head); err != nil || found {
		_ = objectLock.Close()
		if err != nil {
			return nil, fmt.Errorf("inspect pending pack publication before cleanup: %w", err)
		}
		return nil, errors.New("pending pack publication prevents generation cleanup")
	}
	resolver, err := openGeneration(filepath.Join(expectedRoot, current), 0, false)
	if err != nil {
		_ = objectLock.Close()
		return nil, fmt.Errorf("open surviving current pack: %w", err)
	}
	guard := &generationRemovalGuard{
		storeDir: storeDir, storeID: storeIdentity.StoreID, current: current, objectLock: objectLock, resolver: resolver,
		reader: survivingObjectReader{loose: fold.NewObjectStore(storeDir), packed: resolver}, candidate: candidate,
		survival: survival,
	}
	if err := validatePackGenerationRemovalOwnership(ctx, candidate, guard.storeID); err != nil {
		return nil, errors.Join(err, guard.Close())
	}
	guard.proof, err = storage.CaptureExactRemovalProof(ctx, candidate, "pack-generation-removal:"+filepath.Base(candidate.Path))
	if err != nil {
		return nil, errors.Join(err, guard.Close())
	}
	if err := guard.Revalidate(ctx); err != nil {
		return nil, errors.Join(err, guard.Close())
	}
	return guard, nil
}

func (g *generationRemovalGuard) Revalidate(ctx context.Context) error {
	if g == nil || g.objectLock == nil {
		return errors.New("pack-generation removal guard is closed")
	}
	if err := g.revalidateSurvivingStorage(ctx); err != nil {
		return err
	}
	if err := validatePackGenerationRemovalOwnership(ctx, g.candidate, g.storeID); err != nil {
		return err
	}
	proof, err := storage.CaptureExactRemovalProof(ctx, g.candidate, g.proof.OperationID)
	if err != nil {
		return err
	}
	if proof != g.proof {
		return errors.New("pack generation candidate changed after exact ownership proof")
	}
	return nil
}

func (g *generationRemovalGuard) RevalidateStaged(ctx context.Context, candidate storage.GCCandidate) error {
	if g == nil || g.objectLock == nil {
		return errors.New("pack-generation removal guard is closed")
	}
	if err := g.revalidateSurvivingStorage(ctx); err != nil {
		return err
	}
	if err := g.validateStagedCandidate(candidate); err != nil {
		return err
	}
	proof, err := storage.CaptureExactRemovalProof(ctx, candidate, g.proof.OperationID)
	if err != nil {
		return err
	}
	if proof.Files != g.proof.Files || proof.ApparentBytes != g.proof.ApparentBytes || proof.TreeSHA256 != g.proof.TreeSHA256 {
		return errors.New("staged pack generation differs from its exact ownership proof")
	}
	return nil
}

func (g *generationRemovalGuard) revalidateSurvivingStorage(ctx context.Context) error {
	if g == nil || g.objectLock == nil || g.resolver == nil {
		return errors.New("pack-generation removal guard is closed")
	}
	current, err := CurrentGeneration(g.storeDir)
	if err != nil {
		return err
	}
	if current != g.current || g.resolver.Generation() != g.current {
		return fmt.Errorf("pack CURRENT changed during deletion proof from %s to %s", g.current, current)
	}
	packsDir := filepath.Join(g.storeDir, "packs")
	storeIdentity, err := readPackStoreIdentity(packsDir)
	if err != nil {
		return fmt.Errorf("refresh durable pack store identity during deletion proof: %w", err)
	}
	if storeIdentity.StoreID != g.storeID {
		return errors.New("durable pack store identity changed during deletion proof")
	}
	head, currentMarker, err := readPublicationHead(packsDir)
	if err != nil {
		return fmt.Errorf("refresh pack publication head during deletion proof: %w", err)
	}
	if head.Generation != current {
		return fmt.Errorf("pack publication head changed during deletion proof from %s to %s", current, head.Generation)
	}
	if head.StoreID != g.storeID || currentMarker.StoreID != g.storeID {
		return errors.New("authoritative pack publication store identity changed during deletion proof")
	}
	if _, found, err := findPublishedSuccessor(packsDir, head); err != nil || found {
		if err != nil {
			return err
		}
		return errors.New("pending pack publication appeared during deletion proof")
	}
	readAt := time.Now()
	stamp, settled, err := survivalStamp(ctx, g.storeDir, current, readAt)
	if err != nil {
		return fmt.Errorf("stamp surviving storage: %w", err)
	}
	if g.survival.covers(stamp) {
		return nil
	}
	if err := proveSurvivingStorage(ctx, g.storeDir, g.reader); err != nil {
		return err
	}
	after, _, err := survivalStamp(ctx, g.storeDir, current, readAt)
	if err != nil {
		return fmt.Errorf("stamp surviving storage: %w", err)
	}
	if after != stamp {
		return errors.New("manifests or the current pack changed during the surviving-storage proof")
	}
	// A change inside one clock tick leaves no trace in the stamp, so only a
	// settled stamp may stand in for a later proof.
	if settled {
		g.survival.remember(stamp)
	}
	return nil
}

// proveSurvivingStorage reads back every manifest, and every managed session's
// exact manifest, from loose objects and the current pack alone.
//
// What earlier steps already read back from the current pack is not read again.
// Manifests it does not carry alone yet are rebuilt with the loose objects. A
// damaged pack voids all of that, and everything is rebuilt from its bytes.
func proveSurvivingStorage(ctx context.Context, storeDir string, reader survivingObjectReader) error {
	if survivalProofRuns != nil {
		survivalProofRuns()
	}
	references, err := storage.ManagedSessionReferences(ctx, storeDir)
	if err != nil {
		return fmt.Errorf("load managed session references: %w", err)
	}
	_, proof, err := proveCurrent(ctx, storeDir)
	if err != nil {
		return fmt.Errorf("verify current pack bytes: %w", err)
	}
	if proof != nil && !proof.incomplete {
		err := fold.WalkManifestPaths(storeDir, func(path string) error {
			name, err := recoveryManifestName(storeDir, path)
			if err != nil {
				return err
			}
			if _, ok := proof.Manifests[name]; ok {
				return nil
			}
			proven, err := proveManifest(ctx, reader, path)
			if err != nil {
				return fmt.Errorf("surviving storage cannot reconstruct manifest %s: %w", path, err)
			}
			proof.Manifests[name] = proven
			return nil
		})
		if err != nil {
			return err
		}
		return proof.coversReferences(storeDir, references)
	}
	report, err := fold.DoctorWithOptions(ctx, storeDir, fold.DoctorOptions{Reader: reader})
	if err != nil {
		return fmt.Errorf("verify surviving manifest bytes: %w", err)
	}
	if report.IssueCount != 0 || report.VerifiedManifestCount != report.ManifestCount {
		return fmt.Errorf("surviving storage cannot reconstruct %d of %d manifest(s)", report.ManifestCount-report.VerifiedManifestCount, report.ManifestCount)
	}
	manifestsRoot := filepath.Join(filepath.Clean(storeDir), "manifests") + string(filepath.Separator)
	for _, reference := range references {
		if err := storage.ValidateManagedSessionReference(reference); err != nil {
			return fmt.Errorf("verify exact managed manifest %s: %w", reference.SessionID, err)
		}
		manifest, err := fold.LoadManifestPath(reference.ManifestPath)
		if err != nil {
			return fmt.Errorf("load managed manifest %s: %w", reference.SessionID, err)
		}
		if manifest.Session.ID != reference.SessionID || manifest.Source.Bytes != reference.BaseBytes || manifest.Source.SHA256 != reference.BaseSHA256 {
			return fmt.Errorf("managed manifest %s changed during pack cleanup proof", reference.SessionID)
		}
		// The doctor above already read back every manifest under manifests/,
		// and the stamp taken after the proof catches a file that changed since.
		if strings.HasPrefix(filepath.Clean(reference.ManifestPath), manifestsRoot) {
			continue
		}
		if err := fold.VerifyManifest(ctx, reader, manifest); err != nil {
			return fmt.Errorf("reconstruct managed manifest %s without candidate pack: %w", reference.SessionID, err)
		}
	}
	return nil
}

func (g *generationRemovalGuard) validateStagedCandidate(candidate storage.GCCandidate) error {
	if candidate.Kind != g.candidate.Kind || candidate.Files != g.candidate.Files || candidate.ApparentBytes != g.candidate.ApparentBytes {
		return errors.New("staged pack generation metadata differs from the authorized candidate")
	}
	stagingRoot := filepath.Join(g.storeDir, "packs", ".gc-staging")
	relative, err := filepath.Rel(stagingRoot, filepath.Clean(candidate.Path))
	if err != nil {
		return err
	}
	parts := strings.Split(relative, string(filepath.Separator))
	if len(parts) != 2 || len(parts[0]) != 32 || filepath.Base(parts[0]) != parts[0] || parts[1] != filepath.Base(g.candidate.Path) {
		return errors.New("pack generation was not moved to canonical deletion staging")
	}
	if token, err := hex.DecodeString(parts[0]); err != nil || len(token) != 16 {
		return errors.New("pack generation deletion staging token is invalid")
	}
	return nil
}

func validatePackGenerationRemovalOwnership(ctx context.Context, candidate storage.GCCandidate, expectedStoreID string) error {
	directory := filepath.Clean(candidate.Path)
	marker, err := readPublishedGenerationContext(ctx, directory)
	if err != nil {
		return fmt.Errorf("pack generation has no exact publication identity: %w", err)
	}
	if marker.Generation != filepath.Base(directory) {
		return errors.New("pack generation publication identity names another directory")
	}
	if marker.Version != publishedVersion || marker.Kind != publishedKind || marker.StoreID != expectedStoreID || !validPackStoreID(marker.StoreID) {
		return errors.New("pack generation is not bound to this store's durable identity")
	}
	catalog, err := VerifyRecoveryDirectory(ctx, filepath.Dir(filepath.Dir(directory)), directory)
	if err != nil {
		return fmt.Errorf("pack generation recovery identity is incomplete: %w", err)
	}
	if catalog.Generation != marker.Generation {
		return errors.New("pack generation recovery identity names another generation")
	}
	root, err := openPackGenerationRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()
	expected := make(map[string]RecoveryFile)
	for _, identity := range catalog.PackFiles {
		expected[identity.Path] = identity
	}
	for _, identity := range catalog.Files {
		switch identity.Path {
		case indexV3MetaFilename, indexV3ObjectsFile, indexV3BlocksFile:
			expected[identity.Path] = identity
		}
	}
	for name, identity := range expected {
		if filepath.Base(name) != name {
			return fmt.Errorf("pack generation owns a nested runtime file: %s", name)
		}
		if err := verifyRecoveryDiskFileOnce(ctx, root, directory, identity); err != nil {
			return fmt.Errorf("verify exact pack generation file %s: %w", name, err)
		}
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(directory, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink prevents pack generation removal: %s", entry.Name())
		}
		if _, ok := expected[entry.Name()]; ok {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("owned pack generation file has an unsafe type: %s", entry.Name())
			}
			continue
		}
		switch entry.Name() {
		case recoveryArchiveFilename, publishedMarkerFilename:
			if !info.Mode().IsRegular() {
				return fmt.Errorf("pack publication file has an unsafe type: %s", entry.Name())
			}
		case "leases":
			if !info.IsDir() {
				return errors.New("pack lease path is not a plain directory")
			}
			active, err := storage.DirectoryHasActiveLease(path, false)
			if err != nil || active {
				if err == nil {
					err = errors.New("pack generation still has an active lease")
				}
				return err
			}
			if err := validatePackRemovalLeaseTree(path); err != nil {
				return err
			}
		default:
			if info.IsDir() {
				if err := validateEmptyPackRemovalTree(path); err != nil {
					return fmt.Errorf("unknown nonempty pack generation directory %s: %w", entry.Name(), err)
				}
				continue
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("special file prevents pack generation removal: %s", entry.Name())
			}
			if info.Size() != 0 {
				return fmt.Errorf("unknown nonempty pack generation content prevents removal: %s", entry.Name())
			}
		}
	}
	return nil
}

// validatePackRemovalLeaseTree runs only after the caller has proven with the
// lock that no lease in this directory is held. What remains is a lease leaked
// by a killed reader, which still carries the process-ID payload
// storage.AcquireLease writes. Rejecting that payload as unknown content would
// pin the generation forever, because the writer never produces an empty lease.
// Anything that is not a recognized lease artifact still fails closed.
func validatePackRemovalLeaseTree(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("unsafe pack lease content prevents generation removal: %s", path)
		}
		if info.Size() == 0 {
			continue
		}
		if !strings.HasPrefix(entry.Name(), storage.LeaseFilePrefix) || info.Size() > 64 {
			return fmt.Errorf("unknown nonempty pack lease content prevents generation removal: %s", path)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !storage.RecognizedLeaseContent(content) {
			return fmt.Errorf("unknown nonempty pack lease content prevents generation removal: %s", path)
		}
	}
	return nil
}

func validateEmptyPackRemovalTree(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink prevents pack generation removal: %s", path)
		}
		if info.IsDir() {
			if err := validateEmptyPackRemovalTree(path); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("special file prevents pack generation removal: %s", path)
		}
		if info.Size() != 0 {
			return fmt.Errorf("unknown nonempty pack generation content prevents removal: %s", path)
		}
	}
	return nil
}

func (g *generationRemovalGuard) Close() error {
	if g == nil {
		return nil
	}
	var resolverErr, objectErr error
	if g.resolver != nil {
		resolverErr = g.resolver.Close()
		g.resolver = nil
	}
	if g.objectLock != nil {
		objectErr = g.objectLock.Close()
		g.objectLock = nil
	}
	return errors.Join(resolverErr, objectErr)
}

// survivalStamp fingerprints what the surviving-storage proof depends on:
// CURRENT, every manifest file, the managed references and the current pack's
// files. Loose objects are content-addressed and only ever deleted once the
// current pack is proven to hold them, so they need no stamp of their own.
//
// Settled reports whether every stamped time lies far enough before readAt
// that a later write could not share its clock tick.
func survivalStamp(ctx context.Context, storeDir string, current string, readAt time.Time) (string, bool, error) {
	hash := sha256.New()
	var changed []os.FileInfo
	settled := true
	fmt.Fprintf(hash, "current %s\n", current)
	stampFile := func(path string) error {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		changed = append(changed, info)
		change, _ := storage.FileChangeTime(info)
		fmt.Fprintf(hash, "%s %d %d %v\n", path, info.Size(), info.ModTime().UnixNano(), change)
		return nil
	}
	// A published pack file is never rewritten, but it is hard-linked into
	// the generations before and after it. Removing one of those generations
	// drops a link and moves the file's change time, which says nothing about
	// its bytes, and stamping it made every removal void the shared proof.
	// Size and modification time still move with any write to its content.
	stampPackFile := func(path string) error {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.ModTime().Before(readAt.Add(-storage.MetadataSettleWindow())) {
			settled = false
		}
		fmt.Fprintf(hash, "pack %s %d %d\n", path, info.Size(), info.ModTime().UnixNano())
		return nil
	}
	err := fold.WalkManifestPaths(storeDir, func(path string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return stampFile(path)
	})
	if err != nil {
		return "", false, err
	}
	references, err := storage.ManagedSessionReferences(ctx, storeDir)
	if err != nil {
		return "", false, err
	}
	sort.Slice(references, func(i, j int) bool { return references[i].SessionID < references[j].SessionID })
	for _, reference := range references {
		fmt.Fprintf(hash, "managed %s %s %s %d %s\n", reference.SessionID, reference.ManifestPath, reference.ManifestSHA256, reference.BaseBytes, reference.BaseSHA256)
		if err := stampFile(reference.ManifestPath); err != nil {
			return "", false, err
		}
	}
	generation := filepath.Join(storeDir, "packs", current)
	entries, err := os.ReadDir(generation)
	if err != nil {
		return "", false, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if err := stampPackFile(filepath.Join(generation, entry.Name())); err != nil {
			return "", false, err
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), settled && storage.MetadataSettled(readAt, changed...), nil
}
