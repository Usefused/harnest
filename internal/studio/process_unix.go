//go:build !windows

// Starts and stops a command together with the processes it starts, on macOS and Linux.
package studio

import (
	"os/exec"
	"syscall"
)

// isolateProcess gives the command its own group, so stopping it also stops the server it started.
func isolateProcess(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// terminateProcess asks the whole group to stop, or ends it at once with force.
func terminateProcess(command *exec.Cmd, force bool) {
	signal := syscall.SIGTERM
	if force {
		signal = syscall.SIGKILL
	}
	_ = syscall.Kill(-command.Process.Pid, signal)
}
