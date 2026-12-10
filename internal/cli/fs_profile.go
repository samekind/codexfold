package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/pprof"
	"time"
)

// startupCPUProfileRequest names a file in the service log directory. When
// it exists as the service starts, the service removes it and records a CPU
// profile of its first startupCPUProfileDuration into that directory.
const (
	startupCPUProfileRequest  = "startup-cpu-profile.request"
	startupCPUProfileDuration = time.Minute
)

func startRequestedStartupCPUProfile(ctx context.Context, directory string, diagnostics io.Writer) {
	request := filepath.Join(directory, startupCPUProfileRequest)
	if err := os.Remove(request); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			_, _ = fmt.Fprintf(diagnostics, "startup CPU profile request: %v\n", err)
		}
		return
	}
	path := filepath.Join(directory, fmt.Sprintf("cpu-startup-%d-%s.pprof", os.Getpid(), time.Now().UTC().Format("20060102-150405")))
	go writeCPUProfile(ctx, path, startupCPUProfileDuration, diagnostics)
}

// writeCPUProfile records the process's CPU profile for duration into path.
// Only one CPU profile can run at a time; a second request reports that.
func writeCPUProfile(ctx context.Context, path string, duration time.Duration, diagnostics io.Writer) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_, _ = fmt.Fprintf(diagnostics, "CPU profile: %v\n", err)
		return
	}
	if err := pprof.StartCPUProfile(file); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		_, _ = fmt.Fprintf(diagnostics, "CPU profile: %v\n", err)
		return
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	pprof.StopCPUProfile()
	_ = file.Close()
	_, _ = fmt.Fprintf(diagnostics, "wrote CPU profile %s\n", path)
}
