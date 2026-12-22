//go:build !darwin

package mountfs

import (
	"errors"
	"net"
	"os"
)

func nativeFileStreamingAvailable() bool {
	return false
}

func nativeSharedReadFDAvailable() bool {
	return false
}

func sendNativeFile(_ net.Conn, _ *os.File, _ int64, _ int) (int, error) {
	return 0, errors.New("native sendfile is unavailable on this platform")
}

func sendNativeReadFD(_ net.Conn, _ *os.File) error {
	return errors.New("native descriptor transfer is unavailable on this platform")
}

func sendSharedReadFD(_ net.Conn, _ *os.File) error {
	return errors.New("shared descriptor transfer is unavailable on this platform")
}

func prepareNativeSharedReadFD(_ int, _ func([]byte) (int, error)) (*os.File, int, error) {
	return nil, 0, errors.New("shared descriptor transfer is unavailable on this platform")
}
