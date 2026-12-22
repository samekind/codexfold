package cli

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/samekind/codexfold/internal/fold"
	"github.com/samekind/codexfold/internal/nativezst"
)

// The client owns its files: whatever it renames them to or writes in them,
// they fold, read back and take later writes like any other. These cases stand
// for format changes nobody has announced, so none of them may need code.
func TestAnyFileFoldsWhateverItsNameOrContent(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	binary := make([]byte, 300<<10)
	for index := range binary {
		binary[index] = byte(random.Uint32())
	}
	utf16 := []byte{0xff, 0xfe}
	for index := range 4000 {
		for _, char := range fmt.Sprintf("record %d\r\n", index) {
			utf16 = append(utf16, byte(char), 0)
		}
	}
	cases := []struct {
		route   string
		content []byte
	}{
		{"/sessions/2027/W03/thread.cbor", binary},
		{"/sessions/by-project/a/b/c/threadwithoutextension", bytes.Repeat([]byte("key: value\n---\n"), 3000)},
		{"/sessions/2026/12/22/会话 1.jsonl", []byte("{\"torn\":\"record with no end")},
		{"/archived_sessions/v9.session", utf16},
		{"/archived_sessions/zeros.db", make([]byte, 100<<10)},
		{"/archived_sessions/rollout-pretty.jsonl", []byte("{\n  \"pretty\": [\n    1,\n    2\n  ]\n}")},
		{"/sessions/invalid-utf8.jsonl", []byte{'{', '"', 'x', '"', ':', '"', 0xff, '"', '}', '\n'}},
	}
	for _, test := range cases {
		t.Run(filepath.Base(test.route), func(t *testing.T) {
			filesystem, home, store, _, first := daemonEnrollmentFixture(t, []byte("{}\n"))
			nativeRoot := filepath.Dir(filepath.Dir(first))
			nativePath := filepath.Join(nativeRoot, filepath.FromSlash(test.route[1:]))
			if err := os.MkdirAll(filepath.Dir(nativePath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(nativePath, test.content, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, found := candidateKeys(t, home, nativeRoot, store)[nativePath]; !found {
				t.Fatal("the file is not offered for folding")
			}
			id := writeEnrollmentRequestForTest(t, store, test.route, nativePath)
			if err := processEnrollmentRequests(context.Background(), filesystem, home, store); err != nil {
				t.Fatal(err)
			}
			if result := readEnrollmentResultForTest(t, store, id); !result.Committed {
				t.Fatalf("not folded: %+v", result)
			}
			if got := readMountedForTest(t, filesystem, test.route); !bytes.Equal(got, test.content) {
				t.Fatalf("reads back %d bytes, want the original %d", len(got), len(test.content))
			}
			want := append(append([]byte(nil), test.content...), 0, 0xfe, '\n', 'x')
			copy(want[len(want)/2:], "\x00edited\xff")
			writer, errno := filesystem.Open(test.route, os.O_RDWR)
			if errno != 0 {
				t.Fatal(errno)
			}
			for _, span := range [][2]int{{len(test.content), len(want)}, {len(want) / 2, len(want)}} {
				if _, errno := filesystem.Write(writer, want[span[0]:span[1]], int64(span[0])); errno != 0 {
					t.Fatal(errno)
				}
			}
			if errno := filesystem.Release(writer); errno != 0 {
				t.Fatal(errno)
			}
			if got := readMountedForTest(t, filesystem, test.route); !bytes.Equal(got, want) {
				t.Fatal("later writes read back wrong")
			}
		})
	}
}

// Sharing comes from the bytes, so two versions of a file in an unknown format
// cost little more than one.
func TestUnknownFormatsShareWhatTheyHaveInCommon(t *testing.T) {
	random := rand.New(rand.NewPCG(3, 4))
	history := make([]byte, 2<<20)
	for index := range history {
		history[index] = byte(random.Uint32())
	}
	directory, store := t.TempDir(), t.TempDir()
	add := func(name string, content []byte) int64 {
		t.Helper()
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		result, err := fold.Fold(context.Background(), fold.Session{ID: name, RolloutPath: path}, fold.FoldOptions{StoreDir: store, Apply: true})
		if err != nil {
			t.Fatal(err)
		}
		return result.NewStoredBytes
	}
	first := add("first", history)
	fork := append(append([]byte("a longer header than before"), history...), "and a new ending"...)
	if second := add("fork", fork); second > first/10 {
		t.Fatalf("a fork of %d stored bytes added %d", first, second)
	}
}

func TestCompressedFilesGoToTheZstFolderUnderAnyName(t *testing.T) {
	home, store, nativeRoot, _ := nativeEnrollmentFixture(t, true)
	path := filepath.Join(nativeRoot, "sessions", "2027.pack")
	if err := os.WriteFile(path, []byte{0x28, 0xb5, 0x2f, 0xfd, 0, 0}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, found := candidateKeys(t, home, nativeRoot, store)[path]; found {
		t.Fatal("compressed bytes were offered for ordinary folding")
	}
	scan, err := nativezst.ScanNative(context.Background(), nativeRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Candidates) != 1 || scan.Candidates[0].Path != path {
		t.Fatalf("the .zst folder sees %v", scan.Candidates)
	}
}
