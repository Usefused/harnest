//go:build !windows

// Tests Unix process-group signal forwarding and parent-stdin EOF watchdog termination.
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestUnixProcessHelper runs disposable child/grandchild fixtures inside the test binary.
func TestUnixProcessHelper(t *testing.T) {
	switch os.Getenv("HARNEST_UNIX_HELPER") {
	case "child":
		grandchild := unixHelper("grandchild")
		if err := grandchild.Start(); err != nil {
			os.Exit(2)
		}
		record := fmt.Sprintf("%d %d", os.Getpid(), grandchild.Process.Pid)
		if err := os.WriteFile(os.Getenv("HARNEST_UNIX_READY"), []byte(record), 0600); err != nil {
			os.Exit(3)
		}
		time.Sleep(time.Minute)
	case "ignore-term":
		signal.Ignore(syscall.SIGTERM)
		if err := os.WriteFile(os.Getenv("HARNEST_UNIX_READY"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			os.Exit(3)
		}
		time.Sleep(time.Minute)
	case "grandchild":
		time.Sleep(time.Minute)
	case "exit":
		os.Exit(23)
	}
}

// unixHelper spawns this test binary in one helper mode without relying on host shell tools.
func unixHelper(mode string) *exec.Cmd {
	command := exec.Command(os.Args[0], "-test.run=^TestUnixProcessHelper$")
	command.Env = append(os.Environ(), "HARNEST_UNIX_HELPER="+mode)
	return command
}

// TestUnixWatchdogTerminatesProcessGroupOnStdinEOF ensures closing parent stdin kills child and grandchild.
func TestUnixWatchdogTerminatesProcessGroupOnStdinEOF(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ready")
	command := unixHelper("child")
	command.Env = append(command.Env, "HARNEST_UNIX_READY="+marker)
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()

	resultCh := make(chan struct {
		code int
		err  error
	}, 1)
	go func() {
		code, err := waitAgentWithWatchdog(command, reader)
		resultCh <- struct {
			code int
			err  error
		}{code, err}
	}()

	pids := waitUnixPIDs(t, marker, 2)
	// Closing the pipe write end simulates embedding-host exit or crash (stdin EOF).
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-resultCh:
		if res.err != nil {
			t.Fatalf("watchdog wait failed: %v", res.err)
		}
		if res.code == 0 {
			t.Fatal("expected non-zero status when terminated by stdin EOF")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("child process did not terminate after stdin EOF")
	}
	assertUnixPIDsGone(t, pids)
}

// TestUnixWatchdogEscalatesToSIGKILL verifies stubborn children still terminate after the grace window.
func TestUnixWatchdogEscalatesToSIGKILL(t *testing.T) {
	originalGrace := watchdogKillGrace
	watchdogKillGrace = 200 * time.Millisecond
	t.Cleanup(func() { watchdogKillGrace = originalGrace })

	marker := filepath.Join(t.TempDir(), "ready")
	command := unixHelper("ignore-term")
	command.Env = append(command.Env, "HARNEST_UNIX_READY="+marker)
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()

	resultCh := make(chan int, 1)
	go func() {
		code, _ := waitAgentWithWatchdog(command, reader)
		resultCh <- code
	}()

	pids := waitUnixPIDs(t, marker, 1)
	_ = writer.Close()
	select {
	case code := <-resultCh:
		if code != 128+int(syscall.SIGKILL) {
			t.Fatalf("want SIGKILL exit status %d, got %d", 128+int(syscall.SIGKILL), code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SIGTERM-ignoring child survived stdin EOF watchdog")
	}
	assertUnixPIDsGone(t, pids)
}

// TestUnixWatchdogPreservesNormalExitCode ensures open stdin does not block clean child exit.
func TestUnixWatchdogPreservesNormalExitCode(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()

	code, err := waitAgentWithWatchdog(unixHelper("exit"), reader)
	if err != nil || code != 23 {
		t.Fatalf("want exit 23, got %d (err=%v)", code, err)
	}
}

// waitUnixPIDs waits for the helper fixture to publish expected PIDs before closing stdin.
func waitUnixPIDs(t *testing.T, marker string, expected int) []int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(marker)
		if err == nil {
			fields := strings.Fields(string(data))
			if len(fields) == expected {
				return parsePIDs(t, fields)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("unix process helper did not become ready")
	return nil
}

// parsePIDs converts whitespace-delimited PID strings recorded by the fixture.
func parsePIDs(t *testing.T, fields []string) []int {
	t.Helper()
	pids := make([]int, 0, len(fields))
	for _, field := range fields {
		pid, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	return pids
}

// assertUnixPIDsGone polls briefly until every spawned descendant is no longer alive.
func assertUnixPIDsGone(t *testing.T, pids []int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for _, pid := range pids {
		for time.Now().Before(deadline) {
			if err := syscall.Kill(pid, 0); err != nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err := syscall.Kill(pid, 0); err == nil {
			t.Fatalf("process %d survived stdin EOF watchdog", pid)
		}
	}
}
