// Runs the shared protocol fixtures against the built conformance binary.
package unit_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type conformanceCase struct {
	Name    string          `json:"name"`
	Request json.RawMessage `json:"request"`
	Host    []hostStep      `json:"host"`
	Expect  any             `json:"expect"`
}

type hostStep struct {
	Call  any            `json:"call"`
	Reply map[string]any `json:"reply"`
}

func TestConformanceExecMode(t *testing.T) {
	binary, cases := conformanceFixture(t)
	for _, item := range cases {
		t.Run(item.Name, func(t *testing.T) {
			responses := exchange(t, binary, "exec", []conformanceCase{item})
			assertMatches(t, responses[requestID(item)], item.Expect)
		})
	}
}

func TestConformanceServeMode(t *testing.T) {
	binary, cases := conformanceFixture(t)
	responses := exchange(t, binary, "serve", cases)
	for _, item := range cases {
		t.Run(item.Name, func(t *testing.T) {
			assertMatches(t, responses[requestID(item)], item.Expect)
		})
	}
}

// exchange sends the cases to one process, answers calls back into Harnest
// from each case's host steps, and returns the final responses by id.
func exchange(t *testing.T, binary, mode string, cases []conformanceCase) map[string]any {
	t.Helper()
	command := exec.Command(binary)
	command.Env = append(os.Environ(), "HARNEST_UNIT_MODE="+mode)
	stdin, _ := command.StdinPipe()
	stdout, _ := command.StdoutPipe()
	command.Stderr = io.Discard
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	byID := map[string]*conformanceCase{}
	steps := map[string]int{}
	for index := range cases {
		byID[requestID(cases[index])] = &cases[index]
		// Send every request before reading so responses are handled concurrently.
		stdin.Write(append(compact(t, cases[index].Request), '\n'))
	}
	responses := map[string]any{}
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		message := decodeLine(t, scanner.Bytes()).(map[string]any)
		id, _ := message["id"].(string)
		if call, ok := message["call"].(map[string]any); ok {
			answerCall(t, stdin, byID[id], steps, id, call)
			continue
		}
		responses[id] = message
		if len(responses) == len(cases) {
			stdin.Close()
		}
	}
	if err := command.Wait(); err != nil {
		t.Fatalf("%s mode exited with %v", mode, err)
	}
	return responses
}

func answerCall(t *testing.T, stdin io.Writer, item *conformanceCase, steps map[string]int, id string, call map[string]any) {
	t.Helper()
	if item == nil || steps[id] >= len(item.Host) {
		t.Fatalf("unexpected call back into Harnest: %v", call)
	}
	step := item.Host[steps[id]]
	steps[id]++
	assertMatches(t, call, step.Call)
	reply := map[string]any{"seq": call["seq"]}
	for key, value := range step.Reply {
		reply[key] = value
	}
	encoded, _ := json.Marshal(map[string]any{"v": 1, "id": id, "reply": reply})
	stdin.Write(append(encoded, '\n'))
}

func requestID(item conformanceCase) string {
	var request struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(item.Request, &request)
	return request.ID
}

// conformanceFixture compiles the conformance binary and loads sdk/protocol/conformance/cases.json.
func conformanceFixture(t *testing.T) (string, []conformanceCase) {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "conformance")
	build := exec.Command("go", "build", "-o", binary, "../../conformance")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build conformance binary: %v\n%s", err, output)
	}
	raw, err := os.ReadFile("../../../protocol/conformance/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var suite struct {
		Cases []conformanceCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &suite); err != nil {
		t.Fatal(err)
	}
	return binary, suite.Cases
}

func compact(t *testing.T, raw []byte) []byte {
	var buffer bytes.Buffer
	if err := json.Compact(&buffer, raw); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func decodeLine(t *testing.T, line []byte) any {
	t.Helper()
	var value any
	if err := json.Unmarshal(bytes.TrimSpace(line), &value); err != nil {
		t.Fatalf("response is not JSON: %q", line)
	}
	return value
}

// assertMatches applies the matching rules in sdk/protocol/conformance/README.md.
func assertMatches(t *testing.T, got, want any) {
	t.Helper()
	if !matches(got, want) {
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		t.Fatalf("response %s does not match %s", gotJSON, wantJSON)
	}
}

func matches(got, want any) bool {
	switch expected := want.(type) {
	case map[string]any:
		return matchesObject(got, expected)
	case []any:
		actual, ok := got.([]any)
		if !ok || len(actual) != len(expected) {
			return false
		}
		for index := range expected {
			if !matches(actual[index], expected[index]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(got, want)
}

func matchesObject(got any, expected map[string]any) bool {
	if needle, ok := expected["$contains"].(string); ok {
		text, isText := got.(string)
		return isText && strings.Contains(text, needle)
	}
	if _, ok := expected["$present"]; ok {
		return got != nil
	}
	actual, ok := got.(map[string]any)
	if !ok {
		return false
	}
	for key, value := range expected {
		present, exists := actual[key]
		if !exists || !matches(present, value) {
			return false
		}
	}
	return true
}
