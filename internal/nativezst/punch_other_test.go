//go:build !darwin && !linux

package nativezst

import "os"

func releaseTestRange(*os.File, int64, int64) error { return ErrUnsupported }
