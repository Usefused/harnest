// Reads and writes graphs that a Go file defines with harnest.NewGraph.
package workflow

import (
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
)

// goGraph holds the parts of the file that a change replaces.
type goGraph struct {
	text         string
	files        *token.FileSet
	prefix       string
	config       *ast.CompositeLit
	nodes, edges *ast.CompositeLit
}

// readGo finds the only NewGraph call of the file.
func readGo(text string) (*Workflow, error) {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, "agent.go", text, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	calls := goCalls(file, "NewGraph")
	if len(calls) == 0 {
		return nil, ErrNoGraph
	}
	if len(calls) > 1 || len(calls[0].Args) != 1 {
		return nil, computed("The graph")
	}
	graph := &goGraph{text: text, files: files, prefix: goPrefix(calls[0])}
	if graph.config, _ = calls[0].Args[0].(*ast.CompositeLit); graph.config == nil {
		return nil, computed("The graph")
	}
	graph.nodes, _ = goField(graph.config, "Nodes").(*ast.CompositeLit)
	graph.edges, _ = goField(graph.config, "Edges").(*ast.CompositeLit)
	if graph.nodes == nil || (graph.edges == nil && goField(graph.config, "Edges") != nil) {
		return nil, computed("The graph")
	}
	return graph.workflow(file)
}

// goCalls returns the calls of a function, with or without a package in front of it.
func goCalls(root ast.Node, name string) []*ast.CallExpr {
	found := []*ast.CallExpr{}
	ast.Inspect(root, func(node ast.Node) bool {
		if call, ok := node.(*ast.CallExpr); ok && goName(call.Fun) == name {
			found = append(found, call)
		}
		return true
	})
	return found
}

// goName returns the last part of an identifier such as harnest.Edge.
func goName(expression ast.Expr) string {
	switch item := expression.(type) {
	case *ast.Ident:
		return item.Name
	case *ast.SelectorExpr:
		return item.Sel.Name
	default:
		return ""
	}
}

// goPrefix returns the package name of a call with its dot, because a file can import the SDK under any name.
func goPrefix(call *ast.CallExpr) string {
	if selector, ok := call.Fun.(*ast.SelectorExpr); ok {
		if name := goName(selector.X); name != "" {
			return name + "."
		}
	}
	return ""
}

// goField returns the value of a named field.
func goField(literal *ast.CompositeLit, name string) ast.Expr {
	if literal == nil {
		return nil
	}
	for _, element := range literal.Elts {
		if pair, ok := element.(*ast.KeyValueExpr); ok && goName(pair.Key) == name {
			return pair.Value
		}
	}
	return nil
}

// goText returns the value of a string literal, or of the START and END constants.
func goText(expression ast.Expr) (string, bool) {
	if literal, ok := expression.(*ast.BasicLit); ok && literal.Kind == token.STRING {
		value, err := strconv.Unquote(literal.Value)
		return value, err == nil
	}
	if name := goName(expression); name == Start || name == End {
		return name, true
	}
	return "", false
}

// workflow reads all nodes and edges, or reports the first one that is not a literal.
func (g *goGraph) workflow(file *ast.File) (*Workflow, error) {
	result := &Workflow{Steps: []Step{}, Edges: []Edge{}, write: g.write}
	for index, element := range g.nodes.Elts {
		pair, ok := element.(*ast.KeyValueExpr)
		if !ok {
			return nil, computed("A step")
		}
		id, ok := goText(pair.Key)
		if !ok {
			return nil, computed("A step's name")
		}
		step := goStep(file, pair.Value)
		step.ID, step.Expression, step.origin = id, g.source(pair.Value), index+1
		result.Steps = append(result.Steps, step)
	}
	if g.edges == nil {
		return result, nil
	}
	for index, element := range g.edges.Elts {
		edge, ok := g.edge(element)
		if !ok {
			return nil, computed("A connection")
		}
		edge.origin = index + 1
		result.Edges = append(result.Edges, edge)
	}
	return result, nil
}

// goStep recognizes a join, a named subagent, a variable and an agent defined in place.
func goStep(file *ast.File, value ast.Expr) Step {
	if call, ok := value.(*ast.CallExpr); ok {
		if goName(call.Fun) == "JoinNode" {
			return Step{Kind: KindJoin}
		}
		return Step{Kind: KindAgent, Reference: goAgentName(call), Inline: true}
	}
	if name, ok := goText(value); ok {
		return Step{Kind: KindAgent, Reference: name}
	}
	if variable, ok := value.(*ast.Ident); ok {
		return Step{Kind: KindAgent, Reference: goAgentName(goVariable(file, variable.Name))}
	}
	return Step{Kind: KindUnit}
}

// goVariable returns the value that the file gives to a package variable.
func goVariable(file *ast.File, name string) ast.Expr {
	for _, declaration := range file.Decls {
		group, ok := declaration.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range group.Specs {
			if value, ok := spec.(*ast.ValueSpec); ok && len(value.Names) == 1 && len(value.Values) == 1 && value.Names[0].Name == name {
				return value.Values[0]
			}
		}
	}
	return nil
}

// goAgentName returns the literal name in NewAgent(AgentConfig{Name: "..."}).
func goAgentName(expression ast.Expr) string {
	call, ok := expression.(*ast.CallExpr)
	if !ok || goName(call.Fun) != "NewAgent" || len(call.Args) != 1 {
		return ""
	}
	config, _ := call.Args[0].(*ast.CompositeLit)
	name, _ := goText(goField(config, "Name"))
	return name
}

// edge reads Edge(...), EdgeWithRoute(...) and GraphEdge{...}.
func (g *goGraph) edge(element ast.Expr) (Edge, bool) {
	var source, target, route ast.Expr
	switch item := element.(type) {
	case *ast.CallExpr:
		if name := goName(item.Fun); (name != "Edge" && name != "EdgeWithRoute") || len(item.Args) < 2 || len(item.Args) > 3 {
			return Edge{}, false
		}
		source, target = item.Args[0], item.Args[1]
		if len(item.Args) == 3 {
			route = item.Args[2]
		}
	case *ast.CompositeLit:
		source, target, route = goField(item, "Source"), goField(item, "Target"), goField(item, "Route")
	}
	from, okFrom := goText(source)
	to, okTo := goText(target)
	return Edge{Source: from, Target: to, Route: g.route(route)}, okFrom && okTo
}

// route returns a literal value, and the source text of everything else.
func (g *goGraph) route(expression ast.Expr) any {
	if expression == nil || goName(expression) == "nil" {
		return nil
	}
	if name := goName(expression); name == "true" || name == "false" {
		return name == "true"
	}
	if value, ok := goText(expression); ok {
		return value
	}
	source := g.source(expression)
	if number, err := strconv.ParseFloat(source, 64); err == nil {
		return number
	}
	return source
}

// offset converts a position into a place in the text.
func (g *goGraph) offset(position token.Pos) int { return g.files.Position(position).Offset }

// source returns the text of an expression.
func (g *goGraph) source(node ast.Node) string {
	return g.text[g.offset(node.Pos()):g.offset(node.End())]
}

// write replaces the two lists. It formats the file only if the author had formatted it.
func (g *goGraph) write(steps []Step, edges []Edge) (string, error) {
	newSteps, newEdges := []string{}, []string{}
	for _, step := range steps {
		if step.origin == 0 {
			newSteps = append(newSteps, strconv.Quote(step.ID)+": "+g.stepSource(step))
		}
	}
	for _, edge := range edges {
		if edge.origin == 0 {
			newEdges = append(newEdges, g.edgeSource(edge))
		}
	}
	edits := []textEdit{g.replaceList(g.nodes, kept(len(g.nodes.Elts), stepOrigins(steps)), newSteps)}
	if g.edges != nil {
		edits = append(edits, g.replaceList(g.edges, kept(len(g.edges.Elts), edgeOrigins(edges)), newEdges))
	} else {
		edits = append(edits, g.addEdgeList(newEdges))
	}
	return g.format(applyEdits(g.text, edits))
}

// addEdgeList adds the field to a graph that has no connections yet.
func (g *goGraph) addEdgeList(edges []string) textEdit {
	end, comma := g.offset(g.config.Rbrace), ""
	// A literal on one line has no comma after its last field.
	if before := strings.TrimSpace(g.text[:end]); !strings.HasSuffix(before, ",") && len(g.config.Elts) > 0 {
		comma = ", "
	}
	return textEdit{end, end, comma + "Edges: []" + g.prefix + "GraphEdge{\n" + strings.Join(append(edges, ""), ",\n") + "},\n"}
}

// format checks the result and keeps the layout of a file that gofmt would change.
func (g *goGraph) format(result string) (string, error) {
	formatted, err := format.Source([]byte(result))
	if err != nil {
		return "", err
	}
	if before, err := format.Source([]byte(g.text)); err != nil || string(before) != g.text {
		return result, nil
	}
	return string(formatted), nil
}

// stepSource returns the value of a new node.
func (g *goGraph) stepSource(step Step) string {
	if step.Kind == KindJoin {
		return g.prefix + "JoinNode()"
	}
	return strconv.Quote(step.Reference)
}

// edgeSource returns a new edge.
func (g *goGraph) edgeSource(edge Edge) string {
	arguments := []string{}
	for _, name := range []string{edge.Source, edge.Target} {
		if name == Start || name == End {
			arguments = append(arguments, g.prefix+name)
		} else {
			arguments = append(arguments, strconv.Quote(name))
		}
	}
	if route, ok := edge.Route.(string); ok && route != "" {
		arguments = append(arguments, strconv.Quote(route))
	}
	return g.prefix + "Edge(" + strings.Join(arguments, ", ") + ")"
}

// replaceList rebuilds the inside of a literal. A removed element takes its own comments along.
func (g *goGraph) replaceList(literal *ast.CompositeLit, remains []bool, added []string) textEdit {
	open, closing := g.offset(literal.Lbrace)+1, g.offset(literal.Rbrace)
	body := g.text[open:closing]
	if !strings.Contains(body, "\n") && body != "" {
		return textEdit{open, closing, strings.Join(append(g.keptElements(literal, remains), added...), ", ")}
	}
	var result strings.Builder
	cursor := open
	for index, element := range literal.Elts {
		end := lineEnd(g.text, g.offset(element.End()), closing)
		if remains[index] {
			result.WriteString(g.text[cursor:end])
		}
		cursor = end
	}
	for _, element := range added {
		result.WriteString("\n" + element + ",")
	}
	tail := g.text[cursor:closing]
	if tail == "" && len(added) > 0 {
		tail = "\n"
	}
	return textEdit{open, closing, result.String() + tail}
}

// keptElements returns the source of the remaining elements of a one-line literal.
func (g *goGraph) keptElements(literal *ast.CompositeLit, remains []bool) []string {
	elements := []string{}
	for index, element := range literal.Elts {
		if remains[index] {
			elements = append(elements, g.source(element))
		}
	}
	return elements
}

// lineEnd includes the comma after an element and a comment on the same line.
func lineEnd(text string, end, limit int) int {
	rest := text[end:limit]
	trimmed := strings.TrimLeft(rest, " \t")
	if after, ok := strings.CutPrefix(trimmed, ","); ok {
		end, rest = limit-len(after), after
	}
	line, _, _ := strings.Cut(rest, "\n")
	if strings.HasPrefix(strings.TrimSpace(line), "//") {
		end += len(line)
	}
	return end
}
