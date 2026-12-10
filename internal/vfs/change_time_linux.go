//go:build linux

package vfs

import (
	"os"
	"syscall"
	"time"
)

// fileChangeTime returns the inode change time, which every write, truncate
// and attribute change moves forward and which no caller can set.
func fileChangeTime(info os.FileInfo) (time.Time, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(stat.Ctim.Sec, stat.Ctim.Nsec), true
}
