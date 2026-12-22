package storage

import (
	"fmt"
	"os"
)

// FileIdentity names one version of a file that is never edited in place: the
// file itself, its length and when it was last written. It stays the same when
// the file gains or loses a hard link, which is how pack files move from one
// generation to the next.
type FileIdentity struct {
	File      string `json:"file"`
	Size      int64  `json:"size"`
	ModTimeNs int64  `json:"mod_time_ns"`
}

// IdentifyFile reads the identity of the regular file at path.
func IdentifyFile(path string) (FileIdentity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return FileIdentity{}, err
	}
	if !info.Mode().IsRegular() {
		return FileIdentity{}, fmt.Errorf("%s is not a regular file", path)
	}
	key, _, err := physicalFile(path, info)
	if err != nil {
		return FileIdentity{}, err
	}
	return FileIdentity{File: key, Size: info.Size(), ModTimeNs: info.ModTime().UnixNano()}, nil
}
