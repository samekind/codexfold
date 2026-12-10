//go:build !windows

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"syscall"
	"time"
)

// startDiagnosticProfiles writes heap and goroutine profiles of the running
// daemon into directory whenever it receives SIGUSR1 (kill -USR1 <pid>), and
// a CPU profile of the next diagnosticCPUProfileDuration on SIGUSR2, for
// `go tool pprof`. Nothing else uses those signals; without this handler
// they would end the process.
func startDiagnosticProfiles(ctx context.Context, directory string, diagnostics io.Writer) {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGUSR1, syscall.SIGUSR2)
	go func() {
		defer signal.Stop(signals)
		for {
			select {
			case <-ctx.Done():
				return
			case received := <-signals:
				stamp := time.Now().UTC().Format("20060102-150405")
				if received == syscall.SIGUSR2 {
					path := filepath.Join(directory, fmt.Sprintf("cpu-%d-%s.pprof", os.Getpid(), stamp))
					go writeCPUProfile(ctx, path, diagnosticCPUProfileDuration, diagnostics)
					continue
				}
				for _, name := range []string{"heap", "goroutine"} {
					path := filepath.Join(directory, fmt.Sprintf("%s-%d-%s.pprof", name, os.Getpid(), stamp))
					if err := writeProfile(name, path); err != nil {
						_, _ = fmt.Fprintf(diagnostics, "write %s profile: %v\n", name, err)
						continue
					}
					_, _ = fmt.Fprintf(diagnostics, "wrote %s profile %s\n", name, path)
				}
			}
		}
	}()
}

func writeProfile(name string, path string) error {
	if name == "heap" {
		runtime.GC()
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	writeErr := pprof.Lookup(name).WriteTo(file, 0)
	return errors.Join(writeErr, file.Close())
}

const diagnosticCPUProfileDuration = 30 * time.Second
