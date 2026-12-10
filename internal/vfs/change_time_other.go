//go:build !darwin && !linux

package vfs

import (
	"os"
	"time"
)

// fileChangeTime is unavailable here, so unchanged files are hashed again.
func fileChangeTime(os.FileInfo) (time.Time, bool) { return time.Time{}, false }
