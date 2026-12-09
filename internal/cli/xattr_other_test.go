//go:build !darwin && !linux

package cli

import "errors"

func setXattrForTest(string, string, []byte) error {
	return errors.New("extended attributes are not supported on this platform")
}
