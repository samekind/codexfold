package nativezst

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

func releaseTestRange(file *os.File, offset, length int64) error {
	arguments := fpunchhole{offset: offset, length: (length + 4095) &^ 4095}
	if _, _, errno := unix.Syscall(unix.SYS_FCNTL, file.Fd(), uintptr(unix.F_PUNCHHOLE), uintptr(unsafe.Pointer(&arguments))); errno != 0 {
		return errno
	}
	return nil
}
