//go:build darwin || linux

package cli

import "golang.org/x/sys/unix"

func setXattrForTest(path, name string, value []byte) error {
	return unix.Setxattr(path, name, value, 0)
}
