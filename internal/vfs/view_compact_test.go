package vfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/samekind/codexfold/internal/fold"
)

type recordingObjectReader struct {
	data map[string][]byte
	refs []fold.ObjectRef
}

func (r *recordingObjectReader) ReadAt(_ context.Context, ref fold.ObjectRef, destination []byte, offset int64) (int, error) {
	r.refs = append(r.refs, ref)
	return copy(destination, r.data[ref.SHA256][offset:]), nil
}

func TestViewHandsReadersTheManifestReferenceUnchanged(t *testing.T) {
	content := []byte("{\"type\":\"session_meta\"}\n")
	sum := sha256.Sum256(content)
	ref := fold.ObjectRef{SHA256: hex.EncodeToString(sum[:]), RawBytes: int64(len(content)), StoredBytes: 17}
	manifest := fold.Manifest{
		Version: fold.ManifestVersion, Kind: fold.ManifestKind,
		Source: fold.ManifestSource{Bytes: 2 * ref.RawBytes},
		Parts:  []fold.Part{{Kind: "residual", Object: ref}, {Kind: "residual", Object: ref}},
	}
	reader := &recordingObjectReader{data: map[string][]byte{ref.SHA256: content}}
	view, err := NewView(manifest, reader)
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, view.Size())
	if n, err := view.ReadAt(context.Background(), buffer, 0); err != nil || n != len(buffer) {
		t.Fatalf("read: n=%d %v", n, err)
	}
	if string(buffer) != string(content)+string(content) {
		t.Fatalf("read %q", buffer)
	}
	// The second, identical part is copied from the first, not read again.
	if len(reader.refs) != 1 || reader.refs[0] != ref {
		t.Fatalf("reader saw %+v, want one read of %+v", reader.refs, ref)
	}

	upper := manifest
	upper.Parts = []fold.Part{{Kind: "residual", Object: fold.ObjectRef{SHA256: strings.ToUpper(ref.SHA256), RawBytes: ref.RawBytes}}, manifest.Parts[1]}
	if _, err := NewView(upper, reader); err == nil {
		t.Fatal("a digest that does not round-trip was accepted")
	}
}
