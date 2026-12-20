// Command report runs the shared wire contract suite against python and loop and writes contracts/RESULTS.md.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// testEvent mirrors the subset of `go test -json` fields used to build the matrix.
type testEvent struct {
	Action string `json:"Action"`
	Test   string `json:"Test"`
	Output string `json:"Output"`
}

// testResult stores one engine's verdict and first diagnostic line for a test.
type testResult struct {
	Status string
	Note   string
}

// classifications assigns reviewed categories to known loop failures.
var classifications = map[string]string{
	"TestWIRE002_AgentDiscovery":         "loop-bug",
	"TestWIRE014_ClientToolRoundTrip":    "loop-missing",
	"TestWIRE021_FeedbackETagAndIfMatch": "loop-bug",
	"TestWIRE022_OnlineEvaluations":      "loop-bug",
	"TestWIRE025_A2ACardAndJSONRPC":      "loop-bug",
	"TestWIRE026_OpenAPIEnabled":         "loop-missing",
	"TestWIRE028_LimitsAndErrors":        "loop-bug",
}

// main executes the suite for python and loop and writes the markdown report.
func main() {
	outPath := flag.String("out", "contracts/RESULTS.md", "Output markdown path")
	cli := flag.String("cli", os.Getenv("HARNEST_CONTRACT_CLI"), "Path to harnest CLI binary")
	py := flag.String("python", os.Getenv("HARNEST_CONTRACT_PYTHON"), "Path to Python executable")
	enginesCSV := flag.String("engines", "python,loop", "Comma-separated engines to execute")
	flag.Parse()

	engines := parseEngines(*enginesCSV)
	results := map[string]map[string]testResult{}
	testSet := map[string]bool{}
	for _, eng := range engines {
		res := runEngine(eng, *cli, *py)
		results[eng] = res
		for name := range res {
			testSet[name] = true
		}
	}
	names := sortedKeys(testSet)
	markdown := renderMarkdown(engines, names, results)
	// Ensure destination directory exists before writing the generated matrix.
	if err := os.MkdirAll(filepath.Dir(*outPath), 0o755); err != nil {
		fatalf("mkdir %s: %v", filepath.Dir(*outPath), err)
	}
	if err := os.WriteFile(*outPath, []byte(markdown), 0o644); err != nil {
		fatalf("write %s: %v", *outPath, err)
	}
	fmt.Printf("Wrote %s (%d tests across %v)\n", *outPath, len(names), engines)
}

// parseEngines splits and trims the comma-separated engine selector list.
func parseEngines(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		// Skip empty entries caused by trailing or repeated commas.
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

// runEngine invokes `go test -json -count=1 ./contracts/wire` for one engine.
func runEngine(eng, cli, py string) map[string]testResult {
	fmt.Printf("Running wire contract suite against %s...\n", eng)
	cmd := exec.Command("go", "test", "-json", "-count=1", "./contracts/wire")
	cmd.Env = buildEnv(eng, cli, py)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	_ = cmd.Run()
	return parseTestJSON(stdout.Bytes())
}

// buildEnv constructs the subprocess environment for one engine run.
func buildEnv(eng, cli, py string) []string {
	env := append([]string(nil), os.Environ()...)
	env = append(env, "HARNEST_CONTRACT_ENGINE="+eng)
	// Pass CLI path only when explicitly supplied so PATH resolution still works.
	if cli != "" {
		env = append(env, "HARNEST_CONTRACT_CLI="+cli)
	}
	// Pass Python interpreter only when explicitly supplied.
	if py != "" {
		env = append(env, "HARNEST_CONTRACT_PYTHON="+py)
	}
	return env
}

// parseTestJSON extracts top-level TestWIRE* verdicts and concise diagnostic notes.
func parseTestJSON(raw []byte) map[string]testResult {
	out := map[string]testResult{}
	notes := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var ev testEvent
		// Ignore non-JSON stderr banners printed outside `go test -json` records.
		if json.Unmarshal(scanner.Bytes(), &ev) != nil || !isTopLevelWireTest(ev.Test) {
			continue
		}
		recordEvent(ev, out, notes)
	}
	return out
}

// isTopLevelWireTest matches TestWIRE* names excluding nested subtests.
func isTopLevelWireTest(name string) bool {
	return strings.HasPrefix(name, "TestWIRE") && !strings.Contains(name, "/")
}

// recordEvent updates verdicts and captures the first meaningful failure/skip line.
func recordEvent(ev testEvent, out map[string]testResult, notes map[string]string) {
	switch ev.Action {
	case "output":
		captureNote(ev.Test, ev.Output, notes)
	case "pass":
		out[ev.Test] = testResult{Status: "PASS"}
	case "skip":
		out[ev.Test] = testResult{Status: "SKIP", Note: notes[ev.Test]}
	case "fail":
		out[ev.Test] = testResult{Status: "FAIL", Note: notes[ev.Test]}
	}
}

// captureNote stores the first concise assertion line for a test.
func captureNote(testName, output string, notes map[string]string) {
	// Keep the earliest diagnostic line because follow-up lines are usually logs.
	if notes[testName] != "" {
		return
	}
	line := strings.TrimSpace(output)
	// Ignore Go test runner framing lines.
	if line == "" || strings.HasPrefix(line, "===") || strings.HasPrefix(line, "---") {
		return
	}
	// Strip the `file.go:line: ` prefix when present for compact markdown tables.
	if idx := strings.Index(line, ".go:"); idx > 0 {
		if colon := strings.Index(line[idx+4:], ": "); colon >= 0 {
			line = strings.TrimSpace(line[idx+4+colon+2:])
		}
	}
	// Escape pipes and bound length so markdown table cells stay readable.
	line = strings.ReplaceAll(line, "|", "\\|")
	if len(line) > 140 {
		line = line[:137] + "..."
	}
	notes[testName] = line
}

// renderMarkdown formats the summary counts and test matrix table.
func renderMarkdown(engines, names []string, results map[string]map[string]testResult) string {
	var b strings.Builder
	b.WriteString("# Wire Contract Conformance Results\n\n")
	fmt.Fprintf(&b, "Generated: `%s`\n\n", time.Now().UTC().Format(time.RFC3339))
	writeSummary(&b, engines, results)
	b.WriteString("\n## Test Matrix\n\n")
	b.WriteString("| Test |")
	for _, eng := range engines {
		fmt.Fprintf(&b, " %s |", eng)
	}
	b.WriteString(" Loop Classification | Notes |\n| --- |")
	for range engines {
		b.WriteString(" --- |")
	}
	b.WriteString(" --- | --- |\n")
	for _, name := range names {
		writeRow(&b, name, engines, results)
	}
	return b.String()
}

// writeSummary outputs pass/fail/skip totals per engine.
func writeSummary(b *strings.Builder, engines []string, results map[string]map[string]testResult) {
	b.WriteString("## Summary\n\n| Engine | Pass | Fail | Skip |\n| --- | --- | --- | --- |\n")
	for _, eng := range engines {
		pass, fail, skip := countStatuses(results[eng])
		fmt.Fprintf(b, "| `%s` | %d | %d | %d |\n", eng, pass, fail, skip)
	}
}

// countStatuses tallies PASS, FAIL, and SKIP entries for one engine.
func countStatuses(res map[string]testResult) (pass, fail, skip int) {
	for _, r := range res {
		switch r.Status {
		case "PASS":
			pass++
		case "FAIL":
			fail++
		case "SKIP":
			skip++
		}
	}
	return pass, fail, skip
}

// writeRow renders one markdown row covering every engine verdict and classification.
func writeRow(b *strings.Builder, name string, engines []string, results map[string]map[string]testResult) {
	fmt.Fprintf(b, "| `%s` |", name)
	note := ""
	loopFailed := false
	for _, eng := range engines {
		r, ok := results[eng][name]
		// Mark missing entries explicitly if a run aborted before emitting a verdict.
		if !ok {
			b.WriteString(" — |")
			continue
		}
		fmt.Fprintf(b, " %s |", r.Status)
		if eng == "loop" && r.Status == "FAIL" {
			loopFailed = true
		}
		if note == "" && r.Note != "" {
			note = r.Note
		}
	}
	class := ""
	// Only populate failure classification when the loop engine actually failed this test.
	if loopFailed {
		class = classifications[name]
		if class == "" {
			class = "triage-needed"
		}
	}
	fmt.Fprintf(b, " %s | %s |\n", class, note)
}

// sortedKeys returns the map keys sorted lexicographically.
func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// fatalf prints an error message to stderr and exits non-zero.
func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "report: "+format+"\n", args...)
	os.Exit(1)
}
