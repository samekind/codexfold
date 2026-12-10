//go:build !darwin && !linux

package nativezst

import "os"

// Folding Codex .zst files needs released blocks and extended attributes,
// which only darwin and linux provide here; there is nothing to serialize.
func tryLockGate(*os.File) (bool, error) { return true, nil }

func unlockGate(*os.File) error { return nil }
