//go:build !windows

// Waits for the agent process on macOS and Linux.

package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// watchdogKillGrace bounds how long a child process group has to exit on SIGTERM before SIGKILL.
var watchdogKillGrace = 5 * time.Second

// waitAgent forwards shutdown to the whole agent process group and preserves exit status.
func waitAgent(command *exec.Cmd) (int, error) {
	return waitAgentWithWatchdog(command, nil)
}

// waitAgentWithWatchdog forwards signals and terminates the child process group when stdin closes.
func waitAgentWithWatchdog(command *exec.Cmd, stdin io.Reader) (int, error) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	if err := command.Start(); err != nil {
		return 1, err
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	stdinClosed := watchStdin(stdin)
	var graceTimer *time.Timer
	var forceKill <-chan time.Time
	defer func() {
		// Release the grace timer if the child exits cleanly before forced termination fires.
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()
	for {
		select {
		case sig := <-signals:
			_ = syscall.Kill(-command.Process.Pid, sig.(syscall.Signal))
		case <-stdinClosed:
			// Embedding parent closed stdin or died; ask the whole child process group to exit cleanly.
			_ = syscall.Kill(-command.Process.Pid, syscall.SIGTERM)
			stdinClosed = nil
			graceTimer = time.NewTimer(watchdogKillGrace)
			forceKill = graceTimer.C
		case <-forceKill:
			// Escalate to SIGKILL if the child ignores SIGTERM so runtime processes never orphan.
			_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
			forceKill = nil
		case err := <-done:
			return unixExitStatus(err)
		}
	}
}

// unixExitStatus preserves native exit and signal status codes for shell callers.
func unixExitStatus(err error) (int, error) {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		status := exit.Sys().(syscall.WaitStatus)
		if status.Signaled() {
			return 128 + int(status.Signal()), nil
		}
		return exit.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}
