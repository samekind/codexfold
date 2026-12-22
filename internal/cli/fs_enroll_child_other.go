//go:build !windows

package cli

import (
	"os"
	"os/exec"
	"runtime"
)

func configureEnrollmentChild(*exec.Cmd) {}

// backgroundCommand wraps a command so that it runs below everything the user
// does. Each wrapper replaces itself with the command, so signals and the exit
// status are the command's own.
//
// macOS has a lower class than utility, but it slows disk access so much that
// a pack build took five times as long, and a child that holds a session's
// lock has to be able to give it back quickly.
func backgroundCommand(binary string, args []string) (string, []string) {
	wrappers := [][]string{{"/usr/bin/ionice", "-c", "3"}, {"/usr/bin/nice", "-n", "19"}}
	if runtime.GOOS == "darwin" {
		wrappers = [][]string{{"/usr/sbin/taskpolicy", "-c", "utility"}}
	}
	for _, wrapper := range wrappers {
		if info, err := os.Stat(wrapper[0]); err == nil && info.Mode().IsRegular() {
			args = append(append(append([]string{}, wrapper[1:]...), binary), args...)
			binary = wrapper[0]
		}
	}
	return binary, args
}
