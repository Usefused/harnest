// Tests for `harnest run` CLI input validation and opt-in guards.
package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunRejectsAmbiguousOrInvalidInputBeforeCompilation(t *testing.T) {
	tests := []struct {
		name      string
		stdin     string
		arguments []string
		want      string
	}{
		{
			name: "both sources", stdin: "piped prompt", arguments: []string{"run", "agent", "argument prompt"},
			want: "mutually exclusive",
		},
		{
			name: "missing message", arguments: []string{"run", "agent"},
			want: "MESSAGE is required",
		},
		{
			name: "empty positional", arguments: []string{"run", "agent", "   "},
			want: "MESSAGE cannot be empty",
		},
		{
			name: "invalid output", arguments: []string{"run", "agent", "hello", "--output", "yaml"},
			want: "--output must be text, json, or ndjson",
		},
		{
			name: "empty session", arguments: []string{"run", "agent", "hello", "--session", ""},
			want: "--session cannot be empty",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := executeRunForTest(t, strings.NewReader(test.stdin), test.arguments...)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestRunStdinPreservesAuthoredWhitespaceExceptShellNewline(t *testing.T) {
	message, err := readRequiredRunMessage(strings.NewReader("  first line\nsecond line  \r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if message != "  first line\nsecond line  " {
		t.Fatalf("message = %q", message)
	}
}

func TestRunRejectsOversizedStdinBeforeCompilation(t *testing.T) {
	_, err := readRequiredRunMessage(
		strings.NewReader(strings.Repeat("x", maxRunMessageBytes+1)),
	)
	if err == nil || !strings.Contains(err.Error(), "4 MiB") {
		t.Fatalf("error = %v, want bounded input failure", err)
	}
}

func TestRunRequiresExplicitCLIInterfaceBeforeCompilation(t *testing.T) {
	target := filepath.Join(t.TempDir(), "server-only-agent")
	if err := createScaffold(target, "server-only-agent"); err != nil {
		t.Fatal(err)
	}
	// Disable the starter CLI opt-in so `harnest run` must reject before invoking the model.
	cfgPath := filepath.Join(target, "config.yaml")
	updated := strings.Replace(string(mustReadTestFile(t, cfgPath)), "cli: true", "cli: false", 1)
	if err := os.WriteFile(cfgPath, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := executeRunForTest(t, strings.NewReader(""), "run", target, "hello")
	if err == nil || !strings.Contains(err.Error(), "spec.interfaces.cli: true") {
		t.Fatalf("error = %v, want CLI opt-in guidance", err)
	}
}

func enableCLIInterface(t *testing.T, target string) {
	t.Helper()
	config, err := os.OpenFile(
		filepath.Join(target, "config.yaml"), os.O_APPEND|os.O_WRONLY, 0,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.WriteString("  interfaces:\n    cli: true\n"); err != nil {
		_ = config.Close()
		t.Fatal(err)
	}
	if err := config.Close(); err != nil {
		t.Fatal(err)
	}
}

func executeRunForTest(
	t *testing.T, stdin *strings.Reader, arguments ...string,
) (string, string, error) {
	t.Helper()
	command := newRootCommand(defaultSystem(), "test-version")
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetIn(stdin)
	command.SetArgs(arguments)
	err := command.ExecuteContext(context.Background())
	return stdout.String(), stderr.String(), err
}

// TestRunMessageArgumentDoesNotWaitForAnOpenPipe covers CI jobs whose stdin never closes.
func TestRunMessageArgumentDoesNotWaitForAnOpenPipe(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	done := make(chan error, 1)
	go func() {
		message, err := resolveRunMessage([]string{"argument prompt"}, reader)
		if err == nil && message != "argument prompt" {
			err = fmt.Errorf("message = %q", message)
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("harnest run waited for stdin although MESSAGE was given")
	}
}

// TestRunMessageArgumentStillRejectsAFile keeps the mistake visible where reading is safe.
func TestRunMessageArgumentStillRejectsAFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "message.txt")
	if err := os.WriteFile(path, []byte("file prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := resolveRunMessage([]string{"argument prompt"}, file); err == nil {
		t.Fatal("two messages were accepted")
	}
}
