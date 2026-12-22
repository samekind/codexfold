package mountfs

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/samekind/codexfold/internal/vfs"
)

// The mount promises to behave like a plain file: bytes go where the caller
// put them, whatever they are. These tests hold folded and unfolded files to
// the same model, with content no Codex version writes today, so a change of
// format on Codex's side needs no change here.

type exactFixture struct {
	filesystem *Filesystem
	route      string
	session    *vfs.Session
}

func exactFixtures(t *testing.T, base []byte) map[string]exactFixture {
	t.Helper()
	folded := New()
	session := mountSessionFixture(t, "session", base)
	if err := folded.AddSession("session", session); err != nil {
		t.Fatal(err)
	}
	nativeRoot := filepath.Join(t.TempDir(), "native")
	route := "/sessions/2026/12/22/anything-at-all.data"
	if err := os.MkdirAll(filepath.Dir(nativePathFromRoot(nativeRoot, route)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nativePathFromRoot(nativeRoot, route), base, 0o600); err != nil {
		t.Fatal(err)
	}
	unfolded := NewCanonical()
	unfolded.SetNativeRoot(nativeRoot)
	return map[string]exactFixture{
		"folded":   {filesystem: folded, route: "/session.jsonl", session: session},
		"unfolded": {filesystem: unfolded, route: route},
	}
}

func openExact(t *testing.T, fixture exactFixture, flags int) uint64 {
	t.Helper()
	handle, errno := fixture.filesystem.Open(fixture.route, flags)
	if errno != 0 {
		t.Fatalf("open flags=%#x: %v", flags, errno)
	}
	return handle
}

func writeExact(t *testing.T, fixture exactFixture, handle uint64, data []byte, offset int64) {
	t.Helper()
	if n, errno := fixture.filesystem.Write(handle, data, offset); errno != 0 || n != len(data) {
		t.Fatalf("write %d bytes at %d: n=%d errno=%v", len(data), offset, n, errno)
	}
}

func assertExact(t *testing.T, fixture exactFixture, handle uint64, want []byte, context string) {
	t.Helper()
	attribute, errno := fixture.filesystem.Getattr(fixture.route)
	if errno != 0 || attribute.Size != int64(len(want)) {
		t.Fatalf("%s: size=%d errno=%v, want %d", context, attribute.Size, errno, len(want))
	}
	got := make([]byte, len(want)+64)
	n, errno := fixture.filesystem.Read(handle, got, 0)
	if errno != 0 || !bytes.Equal(got[:n], want) {
		at := 0
		for at < min(n, len(want)) && got[at] == want[at] {
			at++
		}
		t.Fatalf("%s: read %d bytes errno=%v, want %d; first difference at %d", context, n, errno, len(want), at)
	}
}

// plainWrite is what pwrite(2) does to a file held in memory.
func plainWrite(file []byte, data []byte, offset int64) []byte {
	if end := int(offset) + len(data); end > len(file) {
		file = append(file, make([]byte, end-len(file))...)
	}
	copy(file[offset:], data)
	return file
}

// A file whose size lands exactly on a page boundary, then grows by two
// records: the kernel sends the first record, then the whole new page again
// with the second one added. Taking the resent page for an append is what
// damaged folded sessions.
func TestResentPageAfterPageBoundaryIsWrittenInPlace(t *testing.T) {
	const page = 16 << 10
	base := append(bytes.Repeat([]byte("a"), page-1), '\n')
	first := []byte("{\"record\":1}\n")
	second := []byte("{\"record\":2}\n")
	for name, fixture := range exactFixtures(t, base) {
		t.Run(name, func(t *testing.T) {
			handle := openExact(t, fixture, os.O_RDWR|os.O_APPEND)
			defer fixture.filesystem.Release(handle)
			writeExact(t, fixture, handle, first, page)
			writeExact(t, fixture, handle, append(bytes.Clone(first), second...), page)
			want := append(append(bytes.Clone(base), first...), second...)
			assertExact(t, fixture, handle, want, "after the resent page")
			if fixture.session != nil && fixture.session.State().BackingPath != "" {
				t.Fatal("a resent page unfolded the session")
			}
		})
	}
}

func TestResentPageAcrossFoldedEndKeepsSessionFolded(t *testing.T) {
	base := bytes.Repeat([]byte("base bytes "), 3000)
	fixture := exactFixtures(t, base)["folded"]
	handle := openExact(t, fixture, os.O_RDWR)
	defer fixture.filesystem.Release(handle)
	pageStart := int64(len(base)) &^ (16<<10 - 1)
	want := bytes.Clone(base)
	for range 20 {
		want = append(want, "\x00\xffmore, not a line"...)
		writeExact(t, fixture, handle, want[pageStart:], pageStart)
	}
	assertExact(t, fixture, handle, want, "after resent pages")
	if state := fixture.session.State(); state.BackingPath != "" {
		t.Fatal("resending unchanged folded bytes unfolded the session")
	}
	// Overwriting after the folded part does not unfold it either.
	at := int64(len(base) + 5)
	writeExact(t, fixture, handle, []byte("CHANGED"), at)
	want = plainWrite(want, []byte("CHANGED"), at)
	assertExact(t, fixture, handle, want, "after changing the unfolded tail")
	if state := fixture.session.State(); state.BackingPath != "" {
		t.Fatal("changing the unfolded tail unfolded the session")
	}
	writeExact(t, fixture, handle, []byte("CHANGED"), 5)
	want = plainWrite(want, []byte("CHANGED"), 5)
	assertExact(t, fixture, handle, want, "after changing the folded part")
}

func TestRandomOperationsMatchAPlainFile(t *testing.T) {
	random := func(r *rand.Rand, n int) []byte {
		data := make([]byte, n)
		for i := range data {
			data[i] = byte(r.Uint32())
		}
		return data
	}
	contents := map[string]func(*rand.Rand, int) []byte{
		"jsonl": func(r *rand.Rand, n int) []byte {
			return fmt.Appendf(nil, "{\"n\":%d,\"text\":%q}\n", r.IntN(1e6), bytes.Repeat([]byte("x"), n))
		},
		"binary": random,
		"text without line ends": func(r *rand.Rand, n int) []byte {
			return bytes.Repeat([]byte{byte('a' + r.IntN(26))}, n+1)
		},
		"blank lines": func(_ *rand.Rand, n int) []byte { return bytes.Repeat([]byte("\n"), n%7+1) },
		"zeros":       func(_ *rand.Rand, n int) []byte { return make([]byte, n+1) },
	}
	for name, content := range contents {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for seed := uint64(1); seed <= 4; seed++ {
				r := rand.New(rand.NewPCG(seed, 22))
				base := content(r, 50_000)
				for kind, fixture := range exactFixtures(t, base) {
					runRandomOperations(t, fixture, bytes.Clone(base), rand.New(rand.NewPCG(seed, 7)), content, fmt.Sprintf("%s seed=%d", kind, seed))
				}
			}
		})
	}
}

func runRandomOperations(t *testing.T, fixture exactFixture, want []byte, r *rand.Rand, content func(*rand.Rand, int) []byte, label string) {
	t.Helper()
	const page = 16 << 10
	handle := openExact(t, fixture, os.O_RDWR|os.O_APPEND)
	follower := openExact(t, fixture, os.O_RDONLY)
	for step := range 120 {
		size := int64(len(want))
		var operation string
		switch r.IntN(10) {
		case 0, 1, 2:
			operation = "append"
			data := content(r, r.IntN(3000))
			writeExact(t, fixture, handle, data, size)
			want = plainWrite(want, data, size)
		case 3, 4:
			// What the kernel does for an append: the page from its start.
			operation = "resend page and append"
			start := size &^ (page - 1)
			data := append(bytes.Clone(want[start:]), content(r, r.IntN(3000))...)
			writeExact(t, fixture, handle, data, start)
			want = plainWrite(want, data, start)
		case 5:
			operation = "append in two pieces, last first"
			data := content(r, 40_000)
			half := len(data) / 2
			writeExact(t, fixture, handle, data[half:], size+int64(half))
			writeExact(t, fixture, handle, data[:half], size)
			want = plainWrite(want, data, size)
		case 6:
			operation = "grow to a page boundary"
			data := make([]byte, page-size%page)
			copy(data, content(r, len(data)))
			writeExact(t, fixture, handle, data, size)
			want = plainWrite(want, data, size)
		case 7:
			operation = "overwrite"
			data := content(r, r.IntN(2000))
			at := r.Int64N(size + 1)
			writeExact(t, fixture, handle, data, at)
			want = plainWrite(want, data, at)
		case 8:
			operation = "truncate"
			target := size - r.Int64N(min(size, 5000)+1)
			if r.IntN(3) == 0 {
				target = size + r.Int64N(5000)
			}
			if errno := fixture.filesystem.Truncate(handle, target); errno != 0 {
				t.Fatalf("%s step %d: truncate to %d: %v", label, step, target, errno)
			}
			if target <= size {
				want = want[:target:target]
			} else {
				want = append(want, make([]byte, target-size)...)
			}
		case 9:
			operation = "sync and reopen"
			if errno := fixture.filesystem.Fsync(handle); errno != 0 {
				t.Fatalf("%s step %d: fsync: %v", label, step, errno)
			}
			if errno := fixture.filesystem.Release(handle); errno != 0 {
				t.Fatalf("%s step %d: release: %v", label, step, errno)
			}
			handle = openExact(t, fixture, os.O_RDWR)
		}
		context := fmt.Sprintf("%s step %d (%s)", label, step, operation)
		assertExact(t, fixture, handle, want, context)
		assertExact(t, fixture, follower, want, context+" seen by a reader opened before")
	}
	_ = fixture.filesystem.Release(follower)
	if errno := fixture.filesystem.Release(handle); errno != 0 {
		t.Fatalf("%s: release: %v", label, errno)
	}
}
