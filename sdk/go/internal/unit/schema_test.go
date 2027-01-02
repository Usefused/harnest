// Tests for JSON Schema generation from Go input types.
package unit

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

type address struct {
	City string `json:"city"`
}

type schemaInput struct {
	Name     string            `json:"name" desc:"Customer name"`
	Count    int               `json:"count" minimum:"1" maximum:"10"`
	Ratio    float64           `json:"ratio,omitempty"`
	Tags     []string          `json:"tags,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
	Optional *bool             `json:"optional"`
	Mode     string            `json:"mode" enum:"fast,slow"`
	When     time.Time         `json:"when,omitempty"`
	Payload  []byte            `json:"payload,omitempty"`
	Address  address           `json:"address"`
	Hidden   string            `json:"-"`
	private  string
	address2 `json:"-"`
	Next     *schemaInput `json:"next,omitempty"`
}

type address2 struct{ Street string }

func TestSchemaFollowsEncodingJSONRules(t *testing.T) {
	_ = schemaInput{}.private
	schema := schemaFor(reflect.TypeOf(schemaInput{}))
	encoded, _ := json.Marshal(schema)
	var got map[string]any
	_ = json.Unmarshal(encoded, &got)

	properties := got["properties"].(map[string]any)
	if _, ok := properties["Hidden"]; ok {
		t.Fatal("json:\"-\" fields must be skipped")
	}
	if _, ok := properties["private"]; ok {
		t.Fatal("unexported fields must be skipped")
	}
	assertSchema(t, properties["name"], `{"type":"string","description":"Customer name"}`)
	assertSchema(t, properties["count"], `{"type":"integer","minimum":1,"maximum":10}`)
	assertSchema(t, properties["mode"], `{"type":"string","enum":["fast","slow"]}`)
	assertSchema(t, properties["when"], `{"type":"string","format":"date-time"}`)
	assertSchema(t, properties["payload"], `{"type":"string","contentEncoding":"base64"}`)
	assertSchema(t, properties["labels"], `{"type":"object","additionalProperties":{"type":"string"}}`)
	assertSchema(t, properties["next"], `{"type":"object"}`)

	required, _ := json.Marshal(got["required"])
	if string(required) != `["name","count","mode","address"]` {
		t.Fatalf("required = %s", required)
	}
}

func TestNonStructInputIsADeclarationProblem(t *testing.T) {
	definition := Tool(func(*Ctx, string) (any, error) { return nil, nil })
	if len(definition.problems) != 1 {
		t.Fatalf("problems = %v", definition.problems)
	}
}

func TestOptionsAreCheckedAgainstTheUnitKind(t *testing.T) {
	tool := Tool(func(*Ctx, struct{}) (any, error) { return nil, nil }).Queue("x").MaxRetries(500)
	task := Task(func(*Ctx, struct{}) (any, error) { return nil, nil }).Approval("no")
	if len(tool.problems) != 3 || len(task.problems) != 1 {
		t.Fatalf("tool problems = %v, task problems = %v", tool.problems, task.problems)
	}
	_, problems := describeUnit(Named("quiet", Tool(func(*Ctx, struct{}) (any, error) { return nil, nil })))
	if len(problems) != 1 {
		t.Fatalf("a unit without a description must be reported: %v", problems)
	}
}

func TestEndRunOnDenyIsDeclaredOnlyWhenSet(t *testing.T) {
	run := func(*Ctx, struct{}) (any, error) { return nil, nil }
	if got := options(Tool(run).Approval("ok?")); !reflect.DeepEqual(got, map[string]any{"approval": "ok?"}) {
		t.Fatalf("default options = %v", got)
	}
	if got := options(Tool(run).Approval("ok?").EndRunOnDeny()); got["on_deny"] != "end_run" {
		t.Fatalf("options = %v", got)
	}
	if task := Task(run).EndRunOnDeny(); len(task.problems) != 1 {
		t.Fatalf("problems = %v", task.problems)
	}
}

func assertSchema(t *testing.T, value any, want string) {
	t.Helper()
	encoded, _ := json.Marshal(value)
	var got, expected any
	_ = json.Unmarshal(encoded, &got)
	_ = json.Unmarshal([]byte(want), &expected)
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("schema = %s, want %s", encoded, want)
	}
}
