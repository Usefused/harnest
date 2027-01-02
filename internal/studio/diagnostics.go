// Checks unsaved editor text for syntax errors in Go, Python, YAML and JSON without running it.
package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/scanner"
	"go/token"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"harnest.dev/harnest/internal/pythonhost"
)

// maxDiagnostics keeps a broken file from flooding the editor.
const maxDiagnostics = 200

type position struct {
	Row    int `json:"row"`
	Column int `json:"column"`
}

type diagnosticItem struct {
	Code     string   `json:"code"`
	Message  string   `json:"message"`
	Severity string   `json:"severity"`
	Start    position `json:"start"`
	End      position `json:"end"`
}

// syntaxError marks one place in the text.
func syntaxError(row, column int, message string) diagnosticItem {
	at := position{Row: max(row, 1), Column: max(column, 1)}
	return diagnosticItem{Code: "syntax-error", Message: message, Severity: "error", Start: at, End: position{at.Row, at.Column + 1}}
}

type draft struct {
	Path string `json:"path"`
	Text string `json:"text"`
}

// checkDraft returns the problems of one editor buffer.
func (s *Server) checkDraft(r *http.Request, body draft) (any, error) {
	items, err := diagnoseBuffer(r.Context(), body.Path, body.Text)
	if err != nil {
		return nil, err
	}
	shown := items[:min(len(items), maxDiagnostics)]
	return map[string]any{"diagnostics": shown, "truncated": len(items) > len(shown)}, nil
}

// diagnoseBuffer selects the check for a file extension. Other formats have none.
func diagnoseBuffer(ctx context.Context, filePath, text string) ([]diagnosticItem, error) {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".go":
		return diagnoseGo(filePath, text), nil
	case ".py":
		return diagnosePython(ctx, text)
	case ".yaml", ".yml":
		return diagnoseYAML(text), nil
	case ".json":
		return diagnoseJSON(text), nil
	default:
		return []diagnosticItem{}, nil
	}
}

// diagnoseGo reports every syntax error the Go parser finds.
func diagnoseGo(filePath, text string) []diagnosticItem {
	_, err := parser.ParseFile(token.NewFileSet(), filePath, text, parser.AllErrors)
	out := []diagnosticItem{}
	var list scanner.ErrorList
	if errors.As(err, &list) {
		for _, item := range list {
			out = append(out, syntaxError(item.Pos.Line, item.Pos.Column, item.Msg))
		}
	}
	return out
}

// pythonCheck parses stdin and prints the first syntax error as JSON.
const pythonCheck = `import ast, json, sys
try:
    ast.parse(sys.stdin.buffer.read())
except SyntaxError as error:
    print(json.dumps({"row": error.lineno or 1, "column": error.offset or 1, "message": error.msg}))
except ValueError as error:
    print(json.dumps({"row": 1, "column": 1, "message": str(error)}))
`

// diagnosePython asks the interpreter that runs the project's units. It never imports the text.
func diagnosePython(ctx context.Context, text string) ([]diagnosticItem, error) {
	python, err := pythonhost.Find()
	if err != nil {
		return nil, &requestError{http.StatusServiceUnavailable, err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, python, "-I", "-c", pythonCheck)
	command.Stdin = strings.NewReader(text)
	output, err := command.Output()
	if err != nil {
		return nil, &requestError{http.StatusServiceUnavailable, "Python could not check this file."}
	}
	var found struct {
		Row, Column int
		Message     string
	}
	// No output means the text parses.
	if len(bytes.TrimSpace(output)) == 0 || json.Unmarshal(output, &found) != nil {
		return []diagnosticItem{}, nil
	}
	return []diagnosticItem{syntaxError(found.Row, found.Column, found.Message)}, nil
}

var yamlErrorLine = regexp.MustCompile(`line (\d+)`)

// diagnoseYAML reports the line that the YAML parser names.
func diagnoseYAML(text string) []diagnosticItem {
	var parsed yaml.Node
	err := yaml.Unmarshal([]byte(text), &parsed)
	if err == nil {
		return []diagnosticItem{}
	}
	row := 1
	if match := yamlErrorLine.FindStringSubmatch(err.Error()); match != nil {
		row, _ = strconv.Atoi(match[1])
	}
	return []diagnosticItem{syntaxError(row, 1, strings.TrimPrefix(err.Error(), "yaml: "))}
}

// diagnoseJSON turns the parser's byte offset into a line and column.
func diagnoseJSON(text string) []diagnosticItem {
	var parsed any
	err := json.Unmarshal([]byte(text), &parsed)
	if err == nil {
		return []diagnosticItem{}
	}
	offset := len(text)
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		offset = min(int(syntax.Offset), len(text))
	}
	before := text[:max(offset-1, 0)]
	row := strings.Count(before, "\n") + 1
	column := len([]rune(before[strings.LastIndex(before, "\n")+1:])) + 1
	return []diagnosticItem{syntaxError(row, column, err.Error())}
}
