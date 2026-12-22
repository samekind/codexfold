package storage

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"
)

// Removing one old pack generation proves its exact bytes at every step that
// could race with another writer. The files are immutable, so within one
// operation a file whose metadata did not move since it was hashed still has
// that digest: a digest memo carried by the context answers the repeats.
// Without a memo every check reads the bytes.
type digestMemo struct {
	mu      sync.Mutex
	results map[string]string
	known   map[FileIdentity]string
}

type digestMemoKey struct{}

// digestLabel is the check whose result known digests can answer.
const digestLabel = "sha256"

// WithDigestMemo starts a memo for one operation. known holds digests that an
// earlier proof recorded for files that are never edited in place.
func WithDigestMemo(ctx context.Context, known map[FileIdentity]string) context.Context {
	return context.WithValue(ctx, digestMemoKey{}, &digestMemo{results: make(map[string]string), known: known})
}

// DigestOnce returns the SHA-256 of the file at path, calling hash only when
// the context's memo cannot vouch for it.
func DigestOnce(ctx context.Context, path string, hash func() (string, error)) (string, error) {
	return CheckOnce(ctx, path, digestLabel, hash)
}

// CheckOnce runs check on the file at path unless the same check already
// succeeded in this operation and the file has not changed since.
func CheckOnce(ctx context.Context, path string, label string, check func() (string, error)) (string, error) {
	memo, _ := ctx.Value(digestMemoKey{}).(*digestMemo)
	if memo == nil {
		return check()
	}
	if label == digestLabel && len(memo.known) != 0 {
		if identity, err := IdentifyFile(path); err == nil {
			if digest, ok := memo.known[identity]; ok {
				return digest, nil
			}
		}
	}
	readAt := time.Now()
	before, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	key, keyed := memoKey(path, label, before)
	if keyed {
		memo.mu.Lock()
		result, ok := memo.results[key]
		memo.mu.Unlock()
		if ok {
			return result, nil
		}
	}
	result, err := check()
	if err != nil {
		return "", err
	}
	// Remember it only if the file did not move around the read and its last
	// change is old enough that a later one would show in its times.
	after, err := os.Lstat(path)
	if err == nil && keyed && FileMetadataUnchanged(before, after) && MetadataSettled(readAt, after) {
		memo.mu.Lock()
		memo.results[key] = result
		memo.mu.Unlock()
	}
	return result, nil
}

func memoKey(path string, label string, info os.FileInfo) (string, bool) {
	changed, ok := fileChangeInstant(info)
	if !ok || !info.Mode().IsRegular() {
		return "", false
	}
	file, _, err := physicalFile(path, info)
	if err != nil {
		return "", false
	}
	return fmt.Sprintf("%s %s %o %d %d %d", label, file, info.Mode(), info.Size(), info.ModTime().UnixNano(), changed.UnixNano()), true
}
