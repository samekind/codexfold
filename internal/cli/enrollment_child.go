package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/samekind/codexfold/internal/launcher"
	"github.com/samekind/codexfold/internal/pack"
	"github.com/samekind/codexfold/internal/storage"
)

type backgroundWorkKey struct{}

// withBackgroundWork marks work nobody is waiting for: the service's own
// cycles. A command the user runs keeps the priority it was started with.
func withBackgroundWork(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundWorkKey{}, true)
}

func isBackgroundWork(ctx context.Context) bool {
	marked, _ := ctx.Value(backgroundWorkKey{}).(bool)
	return marked
}

const (
	// A stopped child gets this long to remove what it had half written.
	enrollmentChildStopGrace = 10 * time.Second
	// More threads would finish sooner but take more of the machine at once.
	backgroundChildProcs = "2"
)

// diskSpacePollInterval is how often a running fold or pack build checks that
// the disk still has room.
var diskSpacePollInterval = time.Second

var availableStoreBytes = storage.AvailableBytes

// errDiskFilling names the free-space reserve so that a stopped cycle reports
// the same reason as one that was refused before it started.
var errDiskFilling = errors.New("stopped because the disk is filling up (free-space-reserve)")

var runEnrollmentCommand = func(ctx context.Context, args []string) error {
	if _, ok := ctx.Value(nativeRetirementBatchKey{}).(*nativeRetirementBatch); ok && len(args) >= 3 && args[0] == "fs" && args[1] == "retire-native" {
		return runInProcessNativeRetirement(ctx, args)
	}
	_, err := runEnrollmentChild(ctx, args)
	return err
}

// runEnrollmentChild runs one codexfold command as a child process and returns
// its standard output. Stopping ctx asks the child to finish cleaning up; what
// a killed build leaves behind is removed here.
func runEnrollmentChild(ctx context.Context, args []string) ([]byte, error) {
	binary, err := os.Executable()
	if err != nil {
		return nil, err
	}
	store := enrollmentStoreArgument(args)
	building := len(args) >= 2 && args[0] == "pack" && args[1] == "build"
	if store != "" && (building || args[0] == "fold") {
		var stop func()
		ctx, stop = stopWhenDiskFills(ctx, store)
		defer stop()
	}
	environment, program, arguments := enrollmentChildEnvironment(os.Environ()), binary, args
	if isBackgroundWork(ctx) {
		program, arguments = backgroundCommand(binary, args)
		environment = append(environment, "GOMAXPROCS="+backgroundChildProcs)
	}
	command := exec.CommandContext(ctx, program, arguments...)
	command.Env = environment
	command.Cancel = func() error {
		if err := command.Process.Signal(syscall.SIGTERM); err != nil {
			// Windows has no such signal.
			return command.Process.Kill()
		}
		return nil
	}
	command.WaitDelay = enrollmentChildStopGrace
	configureEnrollmentChild(command)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err = command.Run()
	if err == nil {
		return stdout.Bytes(), nil
	}
	if building {
		// Holding the build's lock proves it is gone, so this never touches a
		// build that is still running.
		_, _ = pack.RemoveAbandonedBuilds(store)
	}
	if cause := context.Cause(ctx); cause != nil {
		return nil, fmt.Errorf("%s: %w", strings.Join(args, " "), cause)
	}
	return nil, fmt.Errorf("%s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()+stdout.String()))
}

func enrollmentStoreArgument(args []string) string {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == "--store" {
			return args[index+1]
		}
	}
	return ""
}

// stopWhenDiskFills cancels ctx once free space falls below half the reserve.
// An operation is admitted only if it leaves the whole reserve free, so
// getting there means something else is filling the disk, and what this
// operation has written so far is better given back.
func stopWhenDiskFills(ctx context.Context, store string) (context.Context, func()) {
	limits, err := storage.LoadLimits(store)
	if err != nil {
		return ctx, func() {}
	}
	floor := limits.FreeSpaceReserveBytes / 2
	watched, cancel := context.WithCancelCause(ctx)
	go func() {
		ticker := time.NewTicker(diskSpacePollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-watched.Done():
				return
			case <-ticker.C:
				if available, err := availableStoreBytes(store); err == nil && available < floor {
					cancel(errDiskFilling)
					return
				}
			}
		}
	}()
	return watched, func() { cancel(nil) }
}

func enrollmentChildEnvironment(environment []string) []string {
	result := make([]string, 0, len(environment))
	for _, value := range environment {
		if strings.HasPrefix(value, launcher.ParentPIDEnvironment+"=") {
			continue
		}
		result = append(result, value)
	}
	return result
}
