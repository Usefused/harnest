// Package workflow reads and changes the graph that a root agent file defines, and leaves the rest of the file as it is.
package workflow

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"
)

// Start and End are the fixed points of every graph.
const (
	Start = "START"
	End   = "END"
)

// Step kinds follow the graph nodes that Harnest runs.
const (
	KindAgent = "agent"
	KindUnit  = "unit"
	KindJoin  = "join"
)

// ErrNoGraph reports a file whose root is not a graph.
var ErrNoGraph = errors.New("this root is a single agent")

// Step is one node. Reference names the agent or tool behind it, if the file says so directly.
type Step struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Reference  string `json:"reference"`
	Expression string `json:"expression"`
	// Inline steps contain the definition of their agent, so removing one would delete that code.
	Inline bool `json:"inline"`

	origin int
}

// Edge connects two steps. Route is a literal value, or the source text of a route that code computes.
type Edge struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Route  any    `json:"route"`

	origin int
}

// Workflow is the graph of one file. An origin of zero marks a step or edge that the file does not contain yet.
type Workflow struct {
	Steps []Step
	Edges []Edge

	write func(steps []Step, edges []Edge) (string, error)
}

// Read finds the graph in a root agent file. ErrNoGraph means that the root is something else.
func Read(file, text string) (*Workflow, error) {
	if path.Ext(file) == ".go" {
		return readGo(text)
	}
	language, err := chainLanguageOf(file)
	if err != nil {
		return nil, err
	}
	return readChain(text, language)
}

// SetEdges returns the file with exactly these edges. Unchanged edges keep their source text.
func (w *Workflow) SetEdges(edges []Edge) (string, error) {
	wanted, used := []Edge{}, map[int]bool{}
	for _, edge := range edges {
		edge.origin = 0
		for _, known := range w.Edges {
			if !used[known.origin] && known.Source == edge.Source && known.Target == edge.Target && reflect.DeepEqual(known.Route, edge.Route) {
				edge.origin = known.origin
				used[known.origin] = true
				break
			}
		}
		if _, text := edge.Route.(string); edge.origin == 0 && edge.Route != nil && !text {
			return "", errors.New("a new route must be text")
		}
		wanted = append(wanted, edge)
	}
	return w.write(w.Steps, wanted)
}

// AddStep returns the file with a new step after an existing one.
func (w *Workflow) AddStep(step Step, after string) (string, error) {
	if slices.ContainsFunc(w.Steps, func(known Step) bool { return known.ID == step.ID }) || step.ID == Start || step.ID == End {
		return "", fmt.Errorf("the workflow already has a step %q", step.ID)
	}
	step.origin = 0
	return w.write(append(slices.Clone(w.Steps), step), append(slices.Clone(w.Edges), Edge{Source: after, Target: step.ID}))
}

// RemoveStep returns the file without a step and its connections.
func (w *Workflow) RemoveStep(id string) (string, error) {
	index := slices.IndexFunc(w.Steps, func(step Step) bool { return step.ID == id })
	switch {
	case index < 0:
		return "", fmt.Errorf("the workflow has no step %q", id)
	case w.Steps[index].Inline:
		return "", fmt.Errorf("step %q contains the definition of its agent. Remove it in the source file", id)
	case len(w.Steps) == 1:
		return "", errors.New("a workflow needs at least one step")
	}
	steps := slices.Delete(slices.Clone(w.Steps), index, index+1)
	edges := slices.DeleteFunc(slices.Clone(w.Edges), func(edge Edge) bool { return edge.Source == id || edge.Target == id })
	return w.write(steps, edges)
}

// kept reports which of the original elements remain, by their position in the file.
func kept(count int, origins []int) []bool {
	remains := make([]bool, count)
	for _, origin := range origins {
		if origin > 0 {
			remains[origin-1] = true
		}
	}
	return remains
}

// stepOrigins and edgeOrigins return where the elements come from.
func stepOrigins(steps []Step) []int {
	origins := []int{}
	for _, step := range steps {
		origins = append(origins, step.origin)
	}
	return origins
}

// edgeOrigins returns where the edges come from.
func edgeOrigins(edges []Edge) []int {
	origins := []int{}
	for _, edge := range edges {
		origins = append(origins, edge.origin)
	}
	return origins
}

// textEdit replaces a range of the file.
type textEdit struct {
	start, end int
	text       string
}

// applyEdits carries out edits from the front. Edits at the same place keep their order.
func applyEdits(text string, edits []textEdit) string {
	slices.SortStableFunc(edits, func(a, b textEdit) int { return cmp.Compare(a.start, b.start) })
	var result strings.Builder
	cursor := 0
	for _, edit := range edits {
		if edit.start > cursor {
			result.WriteString(text[cursor:edit.start])
		}
		result.WriteString(edit.text)
		cursor = max(cursor, edit.end)
	}
	result.WriteString(text[cursor:])
	return result.String()
}

// computed explains why a graph can only be edited in its source.
func computed(what string) error {
	return fmt.Errorf("%s is computed in code, so edit this workflow in its source file", what)
}
