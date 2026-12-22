//go:build darwin && fuse && cgo

package mountfs

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const (
	realCodexTraceBaseBytes  = 51836
	realCodexTraceFinalBytes = 57255
)

type codexWriteReplayOperation struct {
	kind   string
	offset int64
	size   int
	flags  int
}

func TestRealFuseReplaysSanitizedCodexWriteTraceAgainstAPFS(t *testing.T) {
	if os.Getenv("CODEXFOLD_RUN_FUSE_TEST") != "1" {
		t.Skip("set CODEXFOLD_RUN_FUSE_TEST=1 to run the real FUSE-T adapter test")
	}
	root := t.TempDir()
	route := filepath.Join("sessions", "2026", "07", "16", "rollout-trace-replay.jsonl")
	nativeRoot := filepath.Join(root, "native")
	nativePath := filepath.Join(nativeRoot, route)
	referencePath := filepath.Join(root, "apfs-reference.jsonl")
	mountPoint := filepath.Join(root, "mount")
	if err := os.MkdirAll(filepath.Dir(nativePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mountPoint, 0o700); err != nil {
		t.Fatal(err)
	}

	base := exactJSONLRecord(t, realCodexTraceBaseBytes, 'b')
	tail := exactJSONLRecord(t, realCodexTraceFinalBytes-realCodexTraceBaseBytes, 't')
	want := append(append([]byte(nil), base...), tail...)
	for _, target := range []string{referencePath, nativePath} {
		if err := os.WriteFile(target, base, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	operations := loadCodexWriteReplay(t, filepath.Join("testdata", "codex-real-resume-write.trace"))

	var recordedMu sync.Mutex
	var recorded []string
	filesystem := NewCanonical()
	filesystem.SetNativeRoot(nativeRoot)
	stopMount := startRealMountWithOptions(t, HostOptions{
		MountPoint: mountPoint,
		Filesystem: filesystem,
		Foreground: true,
		OperationRecorder: func(operation string) {
			recordedMu.Lock()
			defer recordedMu.Unlock()
			recorded = append(recorded, operation)
		},
	})
	target := filepath.Join(mountPoint, route)
	waitForRealFile(t, target, base)

	replayCodexWriteOperations(t, referencePath, want, operations)
	replayCodexWriteOperations(t, target, want, operations)
	assertNativeBytes(t, nativePath, want)
	assertNativeBytes(t, referencePath, want)
	visible, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(visible, want) {
		t.Fatalf("mounted replay bytes=%d err=%v want=%d", len(visible), err, len(want))
	}

	recordedMu.Lock()
	joined := strings.Join(recorded, "\n")
	recordedMu.Unlock()
	for _, operation := range operations {
		if operation.kind != "write" {
			continue
		}
		marker := fmt.Sprintf("offset=%d bytes=%d result=%d", operation.offset, operation.size, operation.size)
		if !strings.Contains(joined, marker) {
			t.Fatalf("real FUSE trace did not replay %q: %s", marker, joined)
		}
	}
	for _, marker := range []string{"open kind=session flags=0x2", "fsync kind=session", "flush kind=session", "release kind=session"} {
		if !strings.Contains(joined, marker) {
			t.Fatalf("real FUSE replay trace missing %q: %s", marker, joined)
		}
	}
	for _, entry := range strings.Split(joined, "\n") {
		if strings.Contains(entry, "kind=session") && strings.Contains(entry, "result=-") {
			t.Fatalf("real FUSE replay operation failed: %s", entry)
		}
	}
	stopMount()
	waitForRealUnmount(t, mountPoint)
}

func loadCodexWriteReplay(t *testing.T, path string) []codexWriteReplayOperation {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var operations []codexWriteReplayOperation
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		operation := codexWriteReplayOperation{kind: fields[0]}
		switch operation.kind {
		case "open":
			if len(fields) != 2 {
				t.Fatalf("invalid open replay operation: %q", line)
			}
			flags, err := strconv.ParseInt(fields[1], 0, 32)
			if err != nil {
				t.Fatal(err)
			}
			operation.flags = int(flags)
		case "write":
			if len(fields) != 3 {
				t.Fatalf("invalid write replay operation: %q", line)
			}
			offset, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			size, err := strconv.Atoi(fields[2])
			if err != nil {
				t.Fatal(err)
			}
			operation.offset, operation.size = offset, size
		case "fsync", "flush", "release":
			if len(fields) != 1 {
				t.Fatalf("invalid %s replay operation: %q", operation.kind, line)
			}
		default:
			t.Fatalf("unknown replay operation: %q", line)
		}
		operations = append(operations, operation)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return operations
}

func replayCodexWriteOperations(t *testing.T, path string, final []byte, operations []codexWriteReplayOperation) {
	t.Helper()
	var file *os.File
	for _, operation := range operations {
		switch operation.kind {
		case "open":
			if file != nil {
				t.Fatal("replay opened an already-open file")
			}
			var err error
			file, err = os.OpenFile(path, operation.flags, 0)
			if err != nil {
				t.Fatal(err)
			}
		case "write":
			if file == nil || operation.offset < 0 || operation.size < 0 || operation.offset+int64(operation.size) > int64(len(final)) {
				t.Fatalf("invalid replay write: offset=%d size=%d final=%d", operation.offset, operation.size, len(final))
			}
			chunk := final[operation.offset : operation.offset+int64(operation.size)]
			if n, err := file.WriteAt(chunk, operation.offset); err != nil || n != len(chunk) {
				t.Fatalf("replay write offset=%d size=%d: n=%d err=%v", operation.offset, operation.size, n, err)
			}
		case "fsync":
			if file == nil {
				t.Fatal("replay fsync without an open file")
			}
			if err := file.Sync(); err != nil {
				t.Fatal(err)
			}
		case "flush":
			// FUSE emits flush during close; there is no separate portable os.File call.
		case "release":
			if file == nil {
				t.Fatal("replay release without an open file")
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			file = nil
		}
	}
	if file != nil {
		_ = file.Close()
		t.Fatal("replay trace ended with an open file")
	}
}

func exactJSONLRecord(t *testing.T, size int, fill byte) []byte {
	t.Helper()
	prefix := []byte("{\"payload\":\"")
	suffix := []byte("\"}\n")
	if size < len(prefix)+len(suffix) {
		t.Fatalf("JSONL record size %d is too small", size)
	}
	record := append([]byte(nil), prefix...)
	record = append(record, bytes.Repeat([]byte{fill}, size-len(prefix)-len(suffix))...)
	record = append(record, suffix...)
	if len(record) != size {
		t.Fatalf("invalid exact JSONL record: size=%d want=%d", len(record), size)
	}
	return record
}
