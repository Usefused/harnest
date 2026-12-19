// Package procunit owns compiled-unit process execution over the Fused unit protocol (v1 NDJSON) for any language.
package procunit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	// maxProtocolLineBytes caps individual NDJSON response frames at 4 MiB to prevent memory exhaustion.
	maxProtocolLineBytes = 4 * 1024 * 1024
	// defaultDescribeTimeout bounds compile-time unit discovery via describe.
	defaultDescribeTimeout = 15 * time.Second
)

// UnitDescriptor holds one unit entry returned by a compiled unit program's describe response.
type UnitDescriptor struct {
	Name        string         `json:"name"`
	Kind        string         `json:"kind"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema,omitempty"`
	Resumable   bool           `json:"resumable,omitempty"`
	Options     map[string]any `json:"options,omitempty"`
}

// OptionString returns a trimmed string value from descriptor Options when present.
func (d UnitDescriptor) OptionString(key string) string {
	// Return empty when options are omitted or the key is not a string.
	if d.Options == nil {
		return ""
	}
	v, _ := d.Options[key].(string)
	return strings.TrimSpace(v)
}

// OptionBool returns a boolean value from descriptor Options when present.
func (d UnitDescriptor) OptionBool(key string) bool {
	if d.Options == nil {
		return false
	}
	v, _ := d.Options[key].(bool)
	return v
}

// OptionInt returns a positive integer value from descriptor Options when present.
func (d UnitDescriptor) OptionInt(key string) int {
	if d.Options == nil {
		return 0
	}
	switch v := d.Options[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	}
	return 0
}

// Describe spawns a compiled unit command in exec mode and returns its protocol v1 unit catalog.
func Describe(ctx context.Context, command []string, baseDir string, extraEnv map[string]string) ([]UnitDescriptor, error) {
	resolved, err := ResolveCommand(command, baseDir)
	if err != nil {
		return nil, err
	}
	descCtx, cancel := context.WithTimeout(ctx, defaultDescribeTimeout)
	defer cancel()

	cmd := exec.CommandContext(descCtx, resolved[0], resolved[1:]...)
	if baseDir != "" {
		cmd.Dir = baseDir
	}
	cmd.Env = buildUnitEnv("exec", extraEnv)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdin = bytes.NewReader([]byte("{\"v\":1,\"id\":\"describe-1\",\"op\":\"describe\"}\n"))

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("procunit describe stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start unit program %q: %w", resolved[0], err)
	}
	raw, readErr := readBoundedAll(stdout, maxProtocolLineBytes)
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, fmt.Errorf("read describe response: %w", readErr)
	}
	if waitErr != nil && len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("unit describe failed: %w (%s)", waitErr, strings.TrimSpace(stderr.String()))
	}
	return parseDescribeResponse(raw)
}

// parseDescribeResponse decodes the protocol v1 describe envelope and validates unit entries.
func parseDescribeResponse(raw []byte) ([]UnitDescriptor, error) {
	line := firstNonEmptyLine(raw)
	if len(line) == 0 {
		return nil, fmt.Errorf("unit program emitted empty describe response")
	}
	var env struct {
		V        int `json:"v"`
		Describe *struct {
			Units []UnitDescriptor `json:"units"`
		} `json:"describe"`
		Failed *struct {
			Message string `json:"message"`
		} `json:"failed"`
	}
	if err := json.Unmarshal(line, &env); err != nil {
		return nil, fmt.Errorf("decode describe JSON: %w", err)
	}
	// Reject responses whose protocol version does not match v1.
	if env.V != 1 {
		return nil, fmt.Errorf("unsupported unit protocol version %d in describe response", env.V)
	}
	if env.Failed != nil {
		return nil, fmt.Errorf("unit describe failed: %s", env.Failed.Message)
	}
	if env.Describe == nil || len(env.Describe.Units) == 0 {
		return nil, fmt.Errorf("unit program describe returned no units")
	}
	return env.Describe.Units, nil
}

// firstNonEmptyLine extracts the first non-whitespace NDJSON line from raw output.
func firstNonEmptyLine(raw []byte) []byte {
	for _, part := range bytes.Split(raw, []byte("\n")) {
		trimmed := bytes.TrimSpace(part)
		if len(trimmed) > 0 {
			return trimmed
		}
	}
	return nil
}

// ResolveCommand resolves relative paths pointing at files inside baseDir while keeping PATH executables intact.
func ResolveCommand(command []string, baseDir string) ([]string, error) {
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return nil, fmt.Errorf("process_unit requires a non-empty command")
	}
	absBase := ""
	if strings.TrimSpace(baseDir) != "" {
		resolvedBase, err := canonicalDir(baseDir)
		if err != nil {
			return nil, fmt.Errorf("resolve process_unit baseDir: %w", err)
		}
		absBase = resolvedBase
	}
	out := make([]string, len(command))
	for i, token := range command {
		resolved, err := resolveCommandToken(token, absBase, i == 0)
		if err != nil {
			return nil, err
		}
		out[i] = resolved
	}
	return out, nil
}

// resolveCommandToken expands local relative artifact paths safely within absBase.
func resolveCommandToken(token, absBase string, isExe bool) (string, error) {
	// Skip rewriting when no base directory is set or token is an option flag.
	if absBase == "" || token == "" || strings.HasPrefix(token, "-") {
		return token, nil
	}
	// Resolve relative paths containing a separator or matching a file inside absBase.
	if !filepath.IsAbs(token) {
		candidate := filepath.Join(absBase, filepath.FromSlash(token))
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return ensureContainedPath(absBase, candidate)
		}
		if isExe && (strings.Contains(token, "/") || strings.Contains(token, "\\")) {
			return "", fmt.Errorf("process_unit executable %q not found under %s", token, absBase)
		}
		return token, nil
	}
	return token, nil
}

// canonicalDir returns a symlink-resolved absolute directory path.
func canonicalDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// ensureContainedPath verifies candidate stays inside absBase after symlink resolution.
func ensureContainedPath(absBase, candidate string) (string, error) {
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absBase, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("process_unit path %q escapes bundle directory", candidate)
	}
	return resolved, nil
}

// buildUnitEnv constructs subprocess environment preserving host variables and setting HARNEST_UNIT_MODE.
func buildUnitEnv(mode string, extra map[string]string) []string {
	merged := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			merged[k] = v
		}
	}
	for k, v := range extra {
		merged[k] = v
	}
	merged["HARNEST_UNIT_MODE"] = mode
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	return out
}

// readBoundedAll reads up to limit bytes from r, failing if the stream exceeds limit.
func readBoundedAll(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("unit output exceeded %d byte limit", limit)
	}
	return raw, nil
}

// readBoundedLine reads one newline-delimited NDJSON line capped at limit bytes.
func readBoundedLine(reader *bufio.Reader, limit int) ([]byte, error) {
	var buf bytes.Buffer
	for {
		frag, isPrefix, err := reader.ReadLine()
		if len(frag) > 0 {
			if buf.Len()+len(frag) > limit {
				return nil, fmt.Errorf("unit frame exceeded %d byte limit", limit)
			}
			buf.Write(frag)
		}
		if err != nil {
			if errors.Is(err, io.EOF) && buf.Len() > 0 {
				return buf.Bytes(), nil
			}
			return nil, err
		}
		if !isPrefix {
			return buf.Bytes(), nil
		}
	}
}
