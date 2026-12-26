// Package evals parses EvalSet JSON fixtures and resolves directory and per-set test_config.json scoping.
package evals

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// EvalSet represents a parsed *.evalset.json evaluation suite file.
type EvalSet struct {
	EvalSetID   string     `json:"evalSetId"`
	Name        string     `json:"name,omitempty"`
	Description string     `json:"description,omitempty"`
	EvalCases   []EvalCase `json:"evalCases"`
}

// UnmarshalJSON accepts both camelCase (evalSetId/evalCases) and snake_case (eval_set_id/eval_cases) evalset fields.
func (e *EvalSet) UnmarshalJSON(data []byte) error {
	var raw struct {
		EvalSetID      string     `json:"evalSetId"`
		EvalSetIDSnake string     `json:"eval_set_id"`
		Name           string     `json:"name"`
		Description    string     `json:"description"`
		EvalCases      []EvalCase `json:"evalCases"`
		EvalCasesSnake []EvalCase `json:"eval_cases"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	e.EvalSetID = firstNonEmptyEvalStr(raw.EvalSetID, raw.EvalSetIDSnake)
	e.Name = raw.Name
	e.Description = raw.Description
	e.EvalCases = raw.EvalCases
	// Fall back to snake_case eval_cases when camelCase evalCases is absent.
	if len(e.EvalCases) == 0 && len(raw.EvalCasesSnake) > 0 {
		e.EvalCases = raw.EvalCasesSnake
	}
	return nil
}

// EvalCase defines one multi-turn evaluation scenario with optional session seed and rubrics.
type EvalCase struct {
	EvalID       string        `json:"evalId"`
	Conversation []Invocation  `json:"conversation"`
	SessionInput *SessionInput `json:"sessionInput,omitempty"`
	Rubrics      []RubricItem  `json:"rubrics,omitempty"`
}

// UnmarshalJSON accepts both camelCase and snake_case EvalCase fields.
func (c *EvalCase) UnmarshalJSON(data []byte) error {
	var raw struct {
		EvalID            string        `json:"evalId"`
		EvalIDSnake       string        `json:"eval_id"`
		Conversation      []Invocation  `json:"conversation"`
		SessionInput      *SessionInput `json:"sessionInput"`
		SessionInputSnake *SessionInput `json:"session_input"`
		Rubrics           []RubricItem  `json:"rubrics"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	c.EvalID = firstNonEmptyEvalStr(raw.EvalID, raw.EvalIDSnake)
	c.Conversation = raw.Conversation
	c.SessionInput = raw.SessionInput
	if c.SessionInput == nil {
		c.SessionInput = raw.SessionInputSnake
	}
	c.Rubrics = raw.Rubrics
	return nil
}

// SessionInput seeds appName, userId, and initial session state before turn replay.
type SessionInput struct {
	AppName string         `json:"appName,omitempty"`
	UserID  string         `json:"userId,omitempty"`
	State   map[string]any `json:"state,omitempty"`
}

// UnmarshalJSON accepts both camelCase and snake_case SessionInput fields.
func (s *SessionInput) UnmarshalJSON(data []byte) error {
	var raw struct {
		AppName      string         `json:"appName"`
		AppNameSnake string         `json:"app_name"`
		UserID       string         `json:"userId"`
		UserIDSnake  string         `json:"user_id"`
		State        map[string]any `json:"state"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	s.AppName = firstNonEmptyEvalStr(raw.AppName, raw.AppNameSnake)
	s.UserID = firstNonEmptyEvalStr(raw.UserID, raw.UserIDSnake)
	s.State = raw.State
	return nil
}

// Invocation represents one expected conversation turn including user input, final response, and tool trajectory.
type Invocation struct {
	InvocationID     string            `json:"invocationId,omitempty"`
	UserContent      Content           `json:"userContent"`
	FinalResponse    *Content          `json:"finalResponse,omitempty"`
	IntermediateData *IntermediateData `json:"intermediateData,omitempty"`
	Rubrics          []RubricItem      `json:"rubrics,omitempty"`
}

// UnmarshalJSON accepts both camelCase and snake_case Invocation fields.
func (inv *Invocation) UnmarshalJSON(data []byte) error {
	var raw struct {
		InvocationID      string            `json:"invocationId"`
		InvocationIDSnake string            `json:"invocation_id"`
		UserContent       Content           `json:"userContent"`
		UserContentSnake  *Content          `json:"user_content"`
		FinalResponse     *Content          `json:"finalResponse"`
		FinalRespSnake    *Content          `json:"final_response"`
		IntermediateData  *IntermediateData `json:"intermediateData"`
		IntermediateSnake *IntermediateData `json:"intermediate_data"`
		Rubrics           []RubricItem      `json:"rubrics"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	inv.InvocationID = firstNonEmptyEvalStr(raw.InvocationID, raw.InvocationIDSnake)
	inv.UserContent = raw.UserContent
	if len(inv.UserContent.Parts) == 0 && raw.UserContentSnake != nil {
		inv.UserContent = *raw.UserContentSnake
	}
	inv.FinalResponse = raw.FinalResponse
	if inv.FinalResponse == nil {
		inv.FinalResponse = raw.FinalRespSnake
	}
	inv.IntermediateData = raw.IntermediateData
	if inv.IntermediateData == nil {
		inv.IntermediateData = raw.IntermediateSnake
	}
	inv.Rubrics = raw.Rubrics
	return nil
}

// Content models ADK/Harnest message parts inside an eval invocation.
type Content struct {
	Role  string        `json:"role,omitempty"`
	Parts []ContentPart `json:"parts,omitempty"`
}

// PlainText joins all non-empty text parts in c separated by newlines.
func (c Content) PlainText() string {
	var parts []string
	for _, p := range c.Parts {
		if t := strings.TrimSpace(p.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

// ContentPart represents a single content segment inside an eval message.
type ContentPart struct {
	Text string `json:"text,omitempty"`
}

// IntermediateData records expected or actual tool calls and tool responses during a turn.
type IntermediateData struct {
	ToolUses      []ToolUse      `json:"toolUses,omitempty"`
	ToolResponses []ToolResponse `json:"toolResponses,omitempty"`
}

// UnmarshalJSON accepts both camelCase (toolUses/toolResponses) and snake_case (tool_uses/tool_responses).
func (d *IntermediateData) UnmarshalJSON(data []byte) error {
	var raw struct {
		ToolUses           []ToolUse      `json:"toolUses"`
		ToolUsesSnake      []ToolUse      `json:"tool_uses"`
		ToolResponses      []ToolResponse `json:"toolResponses"`
		ToolResponsesSnake []ToolResponse `json:"tool_responses"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	d.ToolUses = raw.ToolUses
	if len(d.ToolUses) == 0 && len(raw.ToolUsesSnake) > 0 {
		d.ToolUses = raw.ToolUsesSnake
	}
	d.ToolResponses = raw.ToolResponses
	if len(d.ToolResponses) == 0 && len(raw.ToolResponsesSnake) > 0 {
		d.ToolResponses = raw.ToolResponsesSnake
	}
	return nil
}

// ToolUse captures one tool invocation name and JSON argument map.
type ToolUse struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

// ToolResponse captures one tool response payload.
type ToolResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response,omitempty"`
}

// RubricItem defines one natural-language grading criterion for LLM-judged metrics.
type RubricItem struct {
	RubricID       string `json:"rubricId,omitempty"`
	RubricContent  string `json:"rubricContent"`
	ExpectedResult string `json:"expectedResult,omitempty"`
}

// UnmarshalJSON accepts camelCase/snake_case keys and both string and object rubricContent forms.
func (r *RubricItem) UnmarshalJSON(data []byte) error {
	var raw struct {
		RubricID            string          `json:"rubricId"`
		RubricIDSnake       string          `json:"rubric_id"`
		RubricContent       json.RawMessage `json:"rubricContent"`
		RubricContentSnake  json.RawMessage `json:"rubric_content"`
		ExpectedResult      string          `json:"expectedResult"`
		ExpectedResultSnake string          `json:"expected_result"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.RubricID = firstNonEmptyEvalStr(raw.RubricID, raw.RubricIDSnake)
	r.ExpectedResult = firstNonEmptyEvalStr(raw.ExpectedResult, raw.ExpectedResultSnake)
	contentRaw := raw.RubricContent
	if len(bytes.TrimSpace(contentRaw)) == 0 {
		contentRaw = raw.RubricContentSnake
	}
	content, err := decodeRubricContent(contentRaw)
	if err != nil {
		return err
	}
	r.RubricContent = content
	return nil
}

// decodeRubricContent extracts plain text from either a JSON string or an ADK rubricContent object.
func decodeRubricContent(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	if trimmed[0] == '"' {
		var s string
		return s, json.Unmarshal(trimmed, &s)
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return "", fmt.Errorf("decode rubricContent: %w", err)
	}
	// Prefer ADK text_property / textProperty / text keys when rubricContent is an object.
	for _, key := range []string{"text_property", "textProperty", "text", "content", "description"} {
		if val, ok := obj[key].(string); ok && strings.TrimSpace(val) != "" {
			return val, nil
		}
	}
	return string(trimmed), nil
}

// TestConfig configures per-directory or per-set metric thresholds and trajectory matching mode.
type TestConfig struct {
	Criteria      map[string]any `json:"criteria,omitempty"`
	Trajectory    string         `json:"trajectory,omitempty"`
	CustomMetrics []string       `json:"customMetrics,omitempty"`
}

// UnmarshalJSON accepts customMetrics/custom_metrics as either a []string list or a map keyed by metric name.
func (tc *TestConfig) UnmarshalJSON(data []byte) error {
	var raw struct {
		Criteria           map[string]any  `json:"criteria"`
		Trajectory         string          `json:"trajectory"`
		CustomMetrics      json.RawMessage `json:"customMetrics"`
		CustomMetricsSnake json.RawMessage `json:"custom_metrics"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	tc.Criteria = raw.Criteria
	tc.Trajectory = raw.Trajectory
	cmRaw := raw.CustomMetrics
	if len(bytes.TrimSpace(cmRaw)) == 0 {
		cmRaw = raw.CustomMetricsSnake
	}
	metrics, err := decodeCustomMetricsList(cmRaw)
	if err != nil {
		return err
	}
	tc.CustomMetrics = metrics
	return nil
}

// decodeCustomMetricsList parses either a JSON string array or an object map whose keys name custom metrics.
func decodeCustomMetricsList(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var list []string
		return list, json.Unmarshal(trimmed, &list)
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, fmt.Errorf("decode customMetrics: %w", err)
	}
	names := make([]string, 0, len(obj))
	for k := range obj {
		names = append(names, k)
	}
	sort.Strings(names)
	return names, nil
}

// firstNonEmptyEvalStr returns the first non-blank string value.
func firstNonEmptyEvalStr(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// Threshold returns the numeric threshold for metricName, falling back to fallback when unset.
func (tc TestConfig) Threshold(metricName string, fallback float64) float64 {
	if tc.Criteria == nil {
		return fallback
	}
	raw, ok := tc.Criteria[metricName]
	if !ok {
		return fallback
	}
	switch v := raw.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case map[string]any:
		if thr, ok := v["threshold"].(float64); ok {
			return thr
		}
	}
	return fallback
}

// ParseEvalSet decodes and validates raw JSON bytes into an EvalSet.
func ParseEvalSet(data []byte) (EvalSet, error) {
	var set EvalSet
	if err := json.Unmarshal(data, &set); err != nil {
		return EvalSet{}, fmt.Errorf("parse evalset json: %w", err)
	}
	if strings.TrimSpace(set.EvalSetID) == "" {
		return EvalSet{}, fmt.Errorf("evalset missing evalSetId")
	}
	return set, nil
}

// LoadEvalSetFile reads, parses, and validates an *.evalset.json file from disk.
func LoadEvalSetFile(path string) (EvalSet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return EvalSet{}, fmt.Errorf("read evalset %q: %w", path, err)
	}
	return ParseEvalSet(data)
}

// LoadTestConfig resolves <set>.test_config.json overriding test_config.json in the evalset directory.
func LoadTestConfig(evalSetPath string) (TestConfig, error) {
	dir := filepath.Dir(evalSetPath)
	base := strings.TrimSuffix(filepath.Base(evalSetPath), ".evalset.json")
	setScoped := filepath.Join(dir, base+".test_config.json")
	dirScoped := filepath.Join(dir, "test_config.json")

	// Per-set config completely replaces the directory-level test_config.json per v0.5.1 rules.
	if cfg, found, err := readOptionalTestConfig(setScoped); err != nil || found {
		return cfg, err
	}
	cfg, _, err := readOptionalTestConfig(dirScoped)
	return cfg, err
}

// readOptionalTestConfig loads a TestConfig file when present, returning found=false if missing.
func readOptionalTestConfig(path string) (TestConfig, bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return TestConfig{}, false, nil
	}
	if err != nil {
		return TestConfig{}, false, fmt.Errorf("read test config %q: %w", path, err)
	}
	var cfg TestConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return TestConfig{}, false, fmt.Errorf("parse test config %q: %w", path, err)
	}
	return cfg, true, nil
}
