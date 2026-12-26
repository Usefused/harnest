//go:build windows

// Starts and stops a command together with the processes it starts, on Windows.
package studio

import (
	"os/exec"
	"strconv"
)

// isolateProcess needs nothing on Windows, where taskkill finds the children itself.
func isolateProcess(*exec.Cmd) {}

// terminateProcess ends the command and every process below it. Windows has no gentler request for them.
func terminateProcess(command *exec.Cmd, _ bool) {
	_ = exec.Command("taskkill", "/PID", strconv.Itoa(command.Process.Pid), "/T", "/F").Run()
}
