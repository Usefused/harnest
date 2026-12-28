// Turns a single root agent into a workflow whose first step is that agent.
package workflow

import (
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"path"
	"regexp"
	"slices"
	"strings"
)

// firstStep is the name of the step that the root agent becomes, and of its variable where one is needed.
const firstStep = "respond"

// errNotPlain reports a root agent that only its author can restructure.
var errNotPlain = errors.New("the root agent is not a plain definition in this file, so create the workflow in the source")

// Convert returns the file with the agent as the first step of a graph. The graph takes the agent's name, because
// Harnest gives the folders of the project to the step with the name of the workflow.
func Convert(file, text string) (string, error) {
	if _, err := Read(file, text); !errors.Is(err, ErrNoGraph) {
		return "", firstError(err, errors.New("this root is already a workflow"))
	}
	converted, err := "", error(nil)
	switch path.Ext(file) {
	case ".go":
		converted, err = convertGo(text)
	case ".py":
		converted, err = convertPython(text)
	case ".ts", ".mts", ".js", ".mjs":
		converted, err = convertNode(text)
	default:
		return "", errors.New("a workflow needs a root agent in code")
	}
	if err != nil {
		return "", err
	}
	if _, err := Read(file, converted); err != nil {
		return "", errNotPlain
	}
	return converted, nil
}

// firstError returns the first error that is set.
func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// convertGo renames RootAgent and adds a graph with the old name.
func convertGo(text string) (string, error) {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, "agent.go", text, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return "", err
	}
	const root = "RootAgent"
	group, call := goRoot(file, root)
	if call == nil {
		return "", errNotPlain
	}
	name := goAgentName(call)
	if name == "" {
		return "", errors.New("give the root agent a name first")
	}
	step := freeName(text, firstStep)
	edits := []textEdit{}
	// The comment above the agent usually starts with its name.
	for _, found := range regexp.MustCompile(`\b`+root+`\b`).FindAllStringIndex(text, -1) {
		if inComment(files, group, found[0]) || isIdentifier(files, file, root, found[0]) {
			edits = append(edits, textEdit{found[0], found[1], step})
		}
	}
	prefix, end := goPrefix(call), files.Position(group.End()).Offset
	edits = append(edits, textEdit{end, end, fmt.Sprintf(`

// %[1]s runs the steps of this workflow.
var %[1]s = %[2]sNewGraph(%[2]sGraphConfig{
	Name: %[3]q,
	Nodes: map[string]any{
		%[4]q: %[5]s,
	},
	Edges: []%[2]sGraphEdge{
		%[2]sEdge(%[2]sSTART, %[4]q),
	},
})`, root, prefix, name, firstStep, step)})
	result, err := format.Source([]byte(applyEdits(text, edits)))
	return string(result), err
}

// goRoot returns the declaration `var RootAgent = harnest.NewAgent(...)`.
func goRoot(file *ast.File, name string) (*ast.GenDecl, *ast.CallExpr) {
	for _, declaration := range file.Decls {
		group, ok := declaration.(*ast.GenDecl)
		if !ok || group.Tok != token.VAR || len(group.Specs) != 1 {
			continue
		}
		if call, ok := goVariable(&ast.File{Decls: []ast.Decl{group}}, name).(*ast.CallExpr); ok && goName(call.Fun) == "NewAgent" {
			return group, call
		}
	}
	return nil, nil
}

// inComment reports whether a place is in the comment above a declaration.
func inComment(files *token.FileSet, group *ast.GenDecl, at int) bool {
	return group.Doc != nil && at >= files.Position(group.Doc.Pos()).Offset && at < files.Position(group.Doc.End()).Offset
}

// isIdentifier reports whether the code uses a name at a place.
func isIdentifier(files *token.FileSet, file *ast.File, name string, at int) bool {
	found := false
	ast.Inspect(file, func(node ast.Node) bool {
		if item, ok := node.(*ast.Ident); ok && item.Name == name && files.Position(item.Pos()).Offset == at {
			found = true
		}
		return !found
	})
	return found
}

// freeName extends a name until the file does not use the name.
func freeName(text, name string) string {
	for regexp.MustCompile(`\b` + name + `\b`).MatchString(text) {
		name += "_step"
	}
	return name
}

var pythonRoot = regexp.MustCompile(`(?m)^(root_agent|app|agent)[ \t]*(?::[^=\n]*)?=[ \t]*Agent\s*\(`)

// convertPython renames the variable of the agent and adds a graph with the old name.
func convertPython(text string) (string, error) {
	code := mask(text, true)
	matches := pythonRoot.FindAllStringSubmatchIndex(code, -1)
	if len(matches) != 1 {
		return "", errNotPlain
	}
	match := matches[0]
	end := closing(code, match[1]-1)
	if end < 0 || !endsLine(code[end:]) {
		return "", errNotPlain
	}
	root := code[match[2]:match[3]]
	name := agentLabel(text, code, match[1], end, true)
	if name == "" {
		return "", errors.New("give the root agent a name first")
	}
	step := freeName(text, firstStep)
	edits := []textEdit{}
	for _, found := range regexp.MustCompile(`\b`+root+`\b`).FindAllStringIndex(code, -1) {
		edits = append(edits, textEdit{found[0], found[1], step})
	}
	edits = append(edits, textEdit{end, end, fmt.Sprintf(
		"\n\n%s = (\n    Graph(%s)\n    .add_agent(%s, %s)\n    .add_edge(START, %s)\n)",
		root, quoted(name), quoted(firstStep), step, quoted(firstStep),
	)})
	return withImports(applyEdits(text, edits), pythonImport, "Graph", "START")
}

var (
	nodeRoot  = regexp.MustCompile(`(?m)^export\s+default\s+agent\s*\(`)
	nodeNamed = regexp.MustCompile(`(?m)^export\s+default\s+([A-Za-z_$][\w$]*)[ \t]*;?[ \t]*$`)
)

// convertNode moves the agent into a constant, unless it has one, and exports a graph instead.
func convertNode(text string) (string, error) {
	code := mask(text, false)
	if match := nodeRoot.FindStringIndex(code); match != nil {
		end := closing(code, match[1]-1)
		if end < 0 || !endsLine(code[end:]) {
			return "", errNotPlain
		}
		name := agentLabel(text, code, match[1], end, false)
		if name == "" {
			return "", errors.New("give the root agent a name first")
		}
		step := freeName(text, firstStep)
		constant := "const " + step + " = " + strings.TrimSpace(text[strings.Index(code[match[0]:], "agent")+match[0]:end])
		return withImports(text[:match[0]]+constant+";\n\n"+nodeGraph(name, step)+text[lineBreak(text, end):], nodeImport, "graph", "START")
	}
	match := nodeNamed.FindStringSubmatchIndex(code)
	if match == nil {
		return "", errNotPlain
	}
	variable := code[match[2]:match[3]]
	c := &chain{chainLanguage: nodeChain, text: text, code: code}
	name := c.agentName(variable)
	if name == "" {
		return "", errNotPlain
	}
	return withImports(text[:match[0]]+nodeGraph(name, variable)+text[match[1]:], nodeImport, "graph", "START")
}

// nodeGraph returns the default export of the new workflow.
func nodeGraph(name, step string) string {
	return fmt.Sprintf("export default graph({ name: %s })\n  .addAgent(%s, %s)\n  .addEdge(START, %s);", quoted(name), quoted(firstStep), step, quoted(firstStep))
}

// agentLabel returns the literal name among the arguments of an agent.
func agentLabel(text, code string, start, end int, python bool) string {
	parts := arguments(code, start, end-1)
	if !python {
		return (&chain{}).nameIn("(" + text[start:end])
	}
	for index, part := range parts {
		source := text[part.start:part.end]
		if after, ok := strings.CutPrefix(source, "name"); ok && strings.HasPrefix(strings.TrimSpace(after), "=") {
			name, _ := literal(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(after), "=")))
			return name
		}
		if name, ok := literal(source); ok && index == 0 {
			return name
		}
	}
	return ""
}

// endsLine reports whether nothing but the end of the statement follows.
func endsLine(rest string) bool {
	line, _, _ := strings.Cut(rest, "\n")
	line = strings.TrimSpace(line)
	return line == "" || line == ";"
}

// lineBreak returns the end of the line at a place.
func lineBreak(text string, at int) int {
	if line := strings.IndexByte(text[at:], '\n'); line >= 0 {
		return at + line
	}
	return len(text)
}

var (
	// Projects import the Python SDK as harnest.sdk and the TypeScript SDK as @harnest/sdk, so only those imports gain names.
	pythonImport = regexp.MustCompile(`(?m)^from\s+harnest\.sdk\s+import\s+(\([^)]*\)|[^\n]*)`)
	nodeImport   = regexp.MustCompile(`import\s*\{([^}]*)\}\s*from\s*["']@harnest/sdk["']`)
	importName   = regexp.MustCompile(`[A-Za-z_$][\w$]*`)
)

// withImports adds names to the import of the Harnest SDK.
func withImports(text string, statement *regexp.Regexp, names ...string) (string, error) {
	code := text
	if statement == pythonImport {
		// A comment behind the import is not a name.
		code = mask(text, true)
	}
	match := statement.FindStringSubmatchIndex(code)
	if match == nil {
		return "", errors.New("import the agent directly from the Harnest SDK first")
	}
	list := code[match[2]:match[3]]
	known := importName.FindAllStringIndex(list, -1)
	if len(known) == 0 {
		return "", errNotPlain
	}
	added := ""
	for _, name := range names {
		if !slices.ContainsFunc(known, func(item []int) bool { return list[item[0]:item[1]] == name }) {
			added += ", " + name
		}
	}
	end := match[2] + known[len(known)-1][1]
	return text[:end] + added + text[end:], nil
}
