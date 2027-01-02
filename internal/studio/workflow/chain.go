// Reads and writes graphs that Python and TypeScript files define with chained calls such as add_edge or addEdge.
package workflow

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// chainLanguage names the calls of one SDK.
type chainLanguage struct {
	python                             bool
	graph, addAgent, addUnit, addJoin  string
	addEdge, agentCall, route, assigns string
}

var (
	pythonChain = chainLanguage{
		python: true, graph: "Graph", addAgent: "add_agent", addUnit: "add_unit", addJoin: "add_join", addEdge: "add_edge",
		agentCall: "Agent", route: "route=", assigns: `^([A-Za-z_]\w*)[ \t]*(?::[^=\n]*)?=[ \t]*\(?\s*$`,
	}
	nodeChain = chainLanguage{
		graph: "graph", addAgent: "addAgent", addUnit: "addUnit", addJoin: "addJoin", addEdge: "addEdge",
		agentCall: "agent", assigns: `^(?:export\s+)?(?:const|let|var)\s+([\w$]+)[^=\n]*=\s*\(?\s*$`,
	}
	nodeDefault = regexp.MustCompile(`(?m)^export\s+default\s+\(?\s*$`)
	callName    = regexp.MustCompile(`^\s*\.\s*([\w$]+)\s*\(`)
	keyword     = regexp.MustCompile(`^(\w+)\s*=[^=]`)
	identifier  = regexp.MustCompile(`^[A-Za-z_$][\w$]*$`)
)

// chainLanguageOf selects the SDK by the file's extension.
func chainLanguageOf(file string) (chainLanguage, error) {
	switch path.Ext(file) {
	case ".py":
		return pythonChain, nil
	case ".ts", ".mts", ".js", ".mjs":
		return nodeChain, nil
	default:
		return chainLanguage{}, ErrNoGraph
	}
}

// chainCall is one call after a dot. Its range starts at the dot.
type chainCall struct {
	span
	name string
	args []span
}

// statement is a row of calls on the graph. Only the first one contains the graph itself.
type statement struct {
	span
	calls []chainCall
}

// chain is a graph and everything that the file adds to it.
type chain struct {
	chainLanguage
	text, code string
	variable   string
	statements []statement
	steps      []placedCall
	edges      []placedCall
}

// placedCall remembers the statement of a call.
type placedCall struct {
	chainCall
	statement int
}

// calls finds a function in the code, but not a method or a definition with the same name.
func calls(code, name string) []int {
	found := []int{}
	pattern := regexp.MustCompile(`(?:^|[^\w.$])(` + name + `)\s*\(`)
	for _, match := range pattern.FindAllStringSubmatchIndex(code, -1) {
		before := strings.TrimRight(code[:match[2]], " \t")
		if !strings.HasSuffix(before, "def") && !strings.HasSuffix(before, "class") && !strings.HasSuffix(before, "function") {
			found = append(found, match[2])
		}
	}
	return found
}

// readChain finds the only graph of the file and all calls on it.
func readChain(text string, language chainLanguage) (*Workflow, error) {
	c := &chain{chainLanguage: language, text: text, code: mask(text, language.python)}
	graphs := calls(c.code, language.graph)
	if len(graphs) == 0 {
		return nil, ErrNoGraph
	}
	if len(graphs) > 1 {
		return nil, computed("The graph")
	}
	end := closing(c.code, graphs[0]+strings.IndexByte(c.code[graphs[0]:], '('))
	if end < 0 {
		return nil, fmt.Errorf("the graph has an open bracket")
	}
	var assigned bool
	if c.variable, assigned = c.assignment(graphs[0]); !assigned {
		return nil, computed("The graph")
	}
	c.addStatement(span{graphs[0], end})
	if err := c.findStatements(); err != nil {
		return nil, err
	}
	return c.workflow()
}

// assignment returns the variable that holds the graph. A default export has none.
func (c *chain) assignment(at int) (string, bool) {
	before := c.code[:at]
	if match := regexp.MustCompile(`(?m)`+c.assigns).FindAllStringSubmatchIndex(before, -1); len(match) > 0 {
		if last := match[len(match)-1]; last[1] == len(before) {
			return before[last[2]:last[3]], true
		}
	}
	matches := nodeDefault.FindAllStringIndex(before, -1)
	return "", !c.python && len(matches) > 0 && matches[len(matches)-1][1] == len(before)
}

// addStatement collects the calls after a graph or its variable.
func (c *chain) addStatement(base span) {
	found := statement{span: base}
	for {
		match := callName.FindStringSubmatchIndex(c.code[found.end:])
		if match == nil {
			break
		}
		open := found.end + match[1] - 1
		end := closing(c.code, open)
		if end < 0 {
			break
		}
		dot := found.end + strings.IndexByte(c.code[found.end:], '.')
		name := c.code[found.end+match[2] : found.end+match[3]]
		found.calls = append(found.calls, chainCall{span{dot, end}, name, arguments(c.code, open+1, end-1)})
		found.end = end
	}
	c.statements = append(c.statements, found)
}

// findStatements collects later calls on the variable. Calls inside a loop or function cannot be edited.
func (c *chain) findStatements() error {
	if c.variable == "" {
		return nil
	}
	pattern := regexp.MustCompile(`(?:^|[^\w.$])(` + regexp.QuoteMeta(c.variable) + `)\s*\.\s*([\w$]+)\s*\(`)
	from := c.statements[0].end
	for {
		match := pattern.FindStringSubmatchIndex(c.code[from:])
		if match == nil {
			return nil
		}
		start, end := from+match[2], from+match[3]
		if !c.adds(c.code[from+match[4] : from+match[5]]) {
			from = end
			continue
		}
		line := c.code[strings.LastIndexByte(c.code[:start], '\n')+1 : start]
		if depthAt(c.code, start) != 0 || line != "" {
			return computed("A part of the graph")
		}
		c.addStatement(span{start, end})
		from = c.statements[len(c.statements)-1].end
	}
}

// adds reports whether a call changes the graph.
func (c *chain) adds(name string) bool {
	return name == c.addAgent || name == c.addUnit || name == c.addJoin || name == c.addEdge
}

// workflow turns the calls into steps and edges.
func (c *chain) workflow() (*Workflow, error) {
	result := &Workflow{Steps: []Step{}, Edges: []Edge{}, write: c.write}
	for index, row := range c.statements {
		for _, call := range row.calls {
			switch {
			case !c.adds(call.name):
				return nil, computed("The graph")
			case call.name == c.addEdge:
				edge, ok := c.edge(call)
				if !ok {
					return nil, computed("A connection")
				}
				c.edges = append(c.edges, placedCall{call, index})
				edge.origin = len(c.edges)
				result.Edges = append(result.Edges, edge)
			default:
				step, ok := c.step(call)
				if !ok {
					return nil, computed("A step's name")
				}
				c.steps = append(c.steps, placedCall{call, index})
				step.origin = len(c.steps)
				result.Steps = append(result.Steps, step)
			}
		}
	}
	return result, nil
}

// values sorts the arguments of a call by parameter, because Python can name them.
func (c *chain) values(call chainCall, names ...string) []string {
	values := make([]string, len(names))
	for position, part := range call.args {
		source := c.text[part.start:part.end]
		if match := keyword.FindStringSubmatchIndex(c.code[part.start:part.end]); c.python && match != nil {
			for index, name := range names {
				if source[match[2]:match[3]] == name {
					values[index] = strings.TrimSpace(source[match[1]-1:])
				}
			}
			continue
		}
		if position < len(values) {
			values[position] = source
		}
	}
	return values
}

// step reads add_agent, add_unit and add_join.
func (c *chain) step(call chainCall) (Step, bool) {
	values := c.values(call, "node_id", "target")
	id, ok := literal(values[0])
	step := Step{ID: id, Kind: KindAgent, Expression: values[1]}
	switch call.name {
	case c.addJoin:
		step.Kind = KindJoin
	case c.addUnit:
		step.Kind = KindUnit
	}
	if name, isText := literal(values[1]); isText {
		step.Reference = name
	} else if step.Kind == KindAgent && identifier.MatchString(values[1]) {
		step.Reference = c.agentName(values[1])
	} else if step.Kind != KindJoin {
		step.Inline = !identifier.MatchString(values[1])
		step.Reference = c.nameIn(values[1])
	}
	return step, ok
}

// agentName returns the literal name of the agent in a variable.
func (c *chain) agentName(variable string) string {
	pattern := regexp.MustCompile(`(?m)^(?:export\s+)?(?:(?:const|let|var)\s+)?` + regexp.QuoteMeta(variable) + `\b[^=\n]*=\s*` + c.agentCall + `\s*\(`)
	match := pattern.FindStringIndex(c.code)
	if match == nil {
		return ""
	}
	end := closing(c.code, match[1]-1)
	if end < 0 {
		return ""
	}
	return agentLabel(c.text, c.code, match[1], end, c.python)
}

var nameField = regexp.MustCompile(`[({,]\s*name\s*[=:]\s*("[^"\n]*"|'[^'\n]*')`)

// nameIn returns the name in the source of an agent.
func (c *chain) nameIn(source string) string {
	if match := nameField.FindStringSubmatch(source); match != nil {
		name, _ := literal(match[1])
		return name
	}
	return ""
}

// edge reads add_edge.
func (c *chain) edge(call chainCall) (Edge, bool) {
	values := c.values(call, "source", "target", "route")
	source, okSource := literal(values[0])
	target, okTarget := literal(values[1])
	return Edge{Source: source, Target: target, Route: routeValue(values[2])}, okSource && okTarget
}

// literal returns the value of a quoted text, or of the START and END constants.
func literal(source string) (string, bool) {
	if source == Start || source == End {
		return source, true
	}
	if len(source) < 2 || strings.IndexByte("\"'`", source[0]) < 0 || source[len(source)-1] != source[0] {
		return "", false
	}
	inside := source[1 : len(source)-1]
	// Anything with an escape or a placeholder is rare in a step's name and stays in the source file.
	if strings.ContainsAny(inside, "\\\"'`$\n") {
		return "", false
	}
	return inside, true
}

// routeValue returns a literal value, and the source text of everything else.
func routeValue(source string) any {
	switch source {
	case "", "None", "null", "undefined":
		return nil
	case "True", "true":
		return true
	case "False", "false":
		return false
	}
	if text, ok := literal(source); ok {
		return text
	}
	if number, err := strconv.ParseFloat(source, 64); err == nil {
		return number
	}
	return source
}

// write removes and adds calls. New steps follow the last step, and new edges follow the last edge.
func (c *chain) write(steps []Step, edges []Edge) (string, error) {
	keptSteps, keptEdges := kept(len(c.steps), stepOrigins(steps)), kept(len(c.edges), edgeOrigins(edges))
	edits := c.removals(keptSteps, keptEdges)
	newSteps, newEdges := []string{}, []string{}
	for _, step := range steps {
		if step.origin == 0 {
			newSteps = append(newSteps, c.stepSource(step))
		}
	}
	for _, edge := range edges {
		if edge.origin == 0 {
			newEdges = append(newEdges, c.edgeSource(edge))
		}
	}
	after := c.insertion(c.steps, span{c.statements[0].start, c.statements[0].end}, 0)
	edits = append(edits, c.insert(after, newSteps)...)
	if len(c.edges) > 0 || len(c.steps) > 0 {
		after = c.insertion(append(append([]placedCall{}, c.steps...), c.edges...), after.span, after.statement)
	}
	return applyEdits(c.text, append(edits, c.insert(after, newEdges)...)), nil
}

// insertion returns the call that comes last in the file.
func (c *chain) insertion(candidates []placedCall, fallback span, index int) placedCall {
	last := placedCall{chainCall{span: fallback}, index}
	for position, call := range candidates {
		if position == 0 || call.end > last.end {
			last = call
		}
	}
	return last
}

// removals deletes calls, and the whole line when none of its calls remains.
func (c *chain) removals(keptSteps, keptEdges []bool) []textEdit {
	remaining := make([]int, len(c.statements))
	removed := []placedCall{}
	collect := func(placed []placedCall, remains []bool) {
		for index, call := range placed {
			if remains[index] {
				remaining[call.statement]++
			} else {
				removed = append(removed, call)
			}
		}
	}
	collect(c.steps, keptSteps)
	collect(c.edges, keptEdges)
	edits := []textEdit{}
	for _, call := range removed {
		if call.statement > 0 && remaining[call.statement] == 0 {
			row := c.statements[call.statement]
			edits = append(edits, textEdit{row.start, c.rowEnd(row), ""})
			continue
		}
		start := len(strings.TrimRight(c.text[:call.start], " \t\r\n"))
		edits = append(edits, textEdit{start, call.end, ""})
	}
	return edits
}

// rowEnd returns the start of the line after a statement.
func (c *chain) rowEnd(row statement) int {
	if line := strings.IndexByte(c.text[row.end:], '\n'); line >= 0 {
		return row.end + line + 1
	}
	return len(c.text)
}

// insert adds calls to a chain in its own layout, or as further statements on the variable.
func (c *chain) insert(after placedCall, sources []string) []textEdit {
	if len(sources) == 0 {
		return nil
	}
	if after.statement == 0 {
		gap := c.gap()
		return []textEdit{{after.end, after.end, gap + strings.Join(sources, gap)}}
	}
	row := c.statements[after.statement]
	semicolon := ""
	if strings.HasPrefix(strings.TrimLeft(c.code[row.end:], " \t"), ";") {
		semicolon = ";"
	}
	text := ""
	for _, source := range sources {
		text += c.variable + source + semicolon + "\n"
	}
	end := c.rowEnd(row)
	if end == len(c.text) && !strings.HasSuffix(c.text, "\n") {
		text = "\n" + strings.TrimSuffix(text, "\n")
	}
	return []textEdit{{end, end, text}}
}

// gap returns the line break and indentation between the calls of the chain.
func (c *chain) gap() string {
	first := c.statements[0]
	if len(first.calls) > 0 {
		for _, call := range first.calls {
			start := len(strings.TrimRight(c.text[:call.start], " \t\r\n"))
			if gap := c.text[start:call.start]; strings.Contains(gap, "\n") {
				return gap
			}
		}
	}
	// Python allows a line break only inside brackets.
	if c.python {
		return ""
	}
	return "\n  "
}

// stepSource returns the call for a new step.
func (c *chain) stepSource(step Step) string {
	if step.Kind == KindJoin {
		return fmt.Sprintf(".%s(%s)", c.addJoin, quoted(step.ID))
	}
	return fmt.Sprintf(".%s(%s, %s)", c.addAgent, quoted(step.ID), quoted(step.Reference))
}

// edgeSource returns the call for a new edge.
func (c *chain) edgeSource(edge Edge) string {
	source := fmt.Sprintf(".%s(%s, %s", c.addEdge, c.point(edge.Source), c.point(edge.Target))
	if route, ok := edge.Route.(string); ok && route != "" {
		source += ", " + c.route + quoted(route)
	}
	return source + ")"
}

// point uses the START and END constants only if the file has them.
func (c *chain) point(name string) string {
	constant := name == Start || name == End
	if constant && regexp.MustCompile(`\b`+name+`\b`).MatchString(c.code) {
		return name
	}
	return quoted(name)
}

// quoted returns a text for both languages.
func quoted(text string) string {
	raw, _ := json.Marshal(text)
	return string(raw)
}
