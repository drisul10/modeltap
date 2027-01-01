package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/prompt"
)

// strictOK checks the rules of the strict form on every object of a schema.
func strictOK(t *testing.T, n any, path string) {
	t.Helper()
	switch v := n.(type) {
	case map[string]any:
		if props, ok := v["properties"].(map[string]any); ok {
			req := map[string]bool{}
			for _, r := range v["required"].([]any) {
				req[r.(string)] = true
			}
			for name := range props {
				if !req[name] {
					t.Errorf("%s: property %s is not required", path, name)
				}
			}
			if v["additionalProperties"] != false {
				t.Errorf("%s: additionalProperties is not false", path)
			}
		} else if v["type"] == "object" {
			t.Errorf("%s: object without properties", path)
		}
		for k, c := range v {
			strictOK(t, c, path+"/"+k)
		}
	case []any:
		for _, c := range v {
			strictOK(t, c, path)
		}
	}
}

func toolPlanSchema(t *testing.T) []byte {
	t.Helper()
	req, e := api.ParseRequest([]byte(`{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"Hi"}],
		"tools":[{"name":"get_weather","description":"Weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`))
	if e != nil {
		t.Fatal(e)
	}
	plan, e := prompt.PlanTools(context.Background(), req)
	if e != nil {
		t.Fatal(e)
	}
	return plan.Schema
}

// Two client schemas that are strict already: a review check and a list of tags.
const reviewSchema = `{"type":"object","properties":{"rating":{"type":"string","enum":["good","bad","mixed"]},
"topic":{"type":"string","enum":["price","quality","delivery","service","other"]},
"score":{"type":"integer","description":"How sure you are of the rating, 0-100"},"verified":{"type":"boolean"},
"reasons":{"type":"array","items":{"type":"string"},"description":"1 to 3 short reasons"},"language":{"type":"string","description":"ISO 639-1 code"}},
"required":["rating","topic","score","verified","reasons","language"],"additionalProperties":false}`

const tagsSchema = `{"type":"object","properties":{"tags":{"type":"array","items":{"type":"object","properties":{
"words":{"type":"array","items":{"type":"string"},"description":"The words of the text that this tag covers"},
"name":{"type":"string","description":"The name of the tag"}},"required":["words","name"],"additionalProperties":false}},
"unused":{"type":"array","items":{"type":"string"},"description":"Words without a tag"}},"required":["tags","unused"],"additionalProperties":false}`

// FR-031.1: WHEN a codex request has a reply schema, THE system SHALL convert it to the strict form
// that codex requires: every property listed as required, optional properties made nullable,
// additionalProperties false on every object, and objects without listed properties passed as JSON
// text fields. codex refused the v1 tool schema and accepted the strict form.
func TestFR031_1_StrictForm(t *testing.T) {
	s, err := newStrict(toolPlanSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(s.Schema, &m)
	strictOK(t, m, "tool")
	props := m["properties"].(map[string]any)
	if !reflect.DeepEqual(props["text"].(map[string]any)["type"], []any{"string", "null"}) {
		t.Fatalf("optional text is not nullable: %v", props["text"])
	}
	if !reflect.DeepEqual(props["tool_calls"].(map[string]any)["type"], []any{"array", "null"}) {
		t.Fatalf("optional tool_calls is not nullable: %v", props["tool_calls"])
	}
	input := props["tool_calls"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)["input"].(map[string]any)
	if input["type"] != "string" {
		t.Fatalf("the free input object is not a JSON text field: %v", input)
	}
	// The two client schemas are strict already and keep their meaning.
	for name, src := range map[string]string{"review": reviewSchema, "tags": tagsSchema} {
		s, err := newStrict([]byte(src))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got, want any
		json.Unmarshal(s.Schema, &got)
		json.Unmarshal([]byte(src), &want)
		strictOK(t, got, name)
		if !reflect.DeepEqual(normalize(got), normalize(want)) {
			t.Fatalf("%s changed:\n got %s\nwant %s", name, s.Schema, src)
		}
	}
	// A root that is not an object goes into "value", and $ref to $defs is inlined.
	s, err = newStrict([]byte(`{"$defs":{"c":{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}},"type":"array","items":{"$ref":"#/$defs/c"}}`))
	if err != nil {
		t.Fatal(err)
	}
	json.Unmarshal(s.Schema, &m)
	strictOK(t, m, "wrapped")
	if !strings.Contains(string(s.Schema), `"value"`) || strings.Contains(string(s.Schema), "$ref") {
		t.Fatalf("wrapped %s", s.Schema)
	}
	b, err := s.Back([]byte(`{"value":[{"n":1},{"n":2}]}`))
	if err != nil || string(b) != `[{"n":1},{"n":2}]` {
		t.Fatalf("back %s %v", b, err)
	}
}

// normalize sorts the required lists, so that two schemas compare by meaning.
func normalize(n any) any {
	switch v := n.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, c := range v {
			if k == "required" {
				var names []string
				for _, r := range c.([]any) {
					names = append(names, r.(string))
				}
				sortStrings(names)
				out[k] = names
				continue
			}
			out[k] = normalize(c)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = normalize(v[i])
		}
		return out
	}
	return n
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// FR-031.2: WHEN a codex structured-output run ends, THE system SHALL convert the reply back, which
// drops the null values of optional properties and parses the JSON text fields, and SHALL then check
// it against the client schema as FR-007.6 says.
func TestFR031_2_ReplyBack(t *testing.T) {
	schema := toolPlanSchema(t)
	s, _ := newStrict(schema)
	b, err := s.Back([]byte(`{"type":"tool_use","text":null,"tool_calls":[{"name":"get_weather","input":"{\"city\":\"Paris\"}"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"tool_calls":[{"input":{"city":"Paris"},"name":"get_weather"}],"type":"tool_use"}` {
		t.Fatalf("back %s", b)
	}
	if err := prompt.CheckJSON(context.Background(), schema, b); err != nil {
		t.Fatalf("converted reply fails the client schema: %v", err)
	}
	if _, err := s.Back([]byte(`{"type":"tool_use","tool_calls":[{"name":"get_weather","input":"{not json"}]}`)); err == nil {
		t.Fatal("a JSON text field without JSON converted")
	}
	opt, _ := newStrict([]byte(`{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"integer"},"meta":{"type":"object"}},"required":["a"]}`))
	b, _ = opt.Back([]byte(`{"a":"x","b":null,"meta":"{\"k\":[1]}"}`))
	if string(b) != `{"a":"x","meta":{"k":[1]}}` {
		t.Fatalf("optional back %s", b)
	}
	if err := prompt.CheckJSON(context.Background(), []byte(`{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}`), []byte(`{"a":1}`)); err == nil {
		t.Fatal("a reply that fails the schema passed")
	}
}

// FR-031.3: IF a client schema uses a keyword that the strict form cannot express, THEN THE system
// SHALL return HTTP 400 with type invalid_request_error and the keyword, and start no run.
func TestFR031_3_RefusedKeywords(t *testing.T) {
	c := New(Config{Path: "/x/codex"})
	for _, kw := range []string{"allOf", "oneOf", "not", "if", "patternProperties", "propertyNames", "minProperties", "dependentRequired", "prefixItems"} {
		schema := `{"type":"object","properties":{"a":{"` + kw + `":[{"type":"string"}]}},"required":["a"]}`
		e := c.CheckSchema([]byte(schema))
		if e == nil || e.Status != 400 || e.Type != "invalid_request_error" || !strings.Contains(e.Message, kw) {
			t.Fatalf("%s: %+v", kw, e)
		}
	}
	for _, bad := range []string{`{"type":"object","properties":{"a":{"$ref":"#/$defs/missing"}}}`, `{"type":["object","array"]}`, `false`} {
		if e := c.CheckSchema([]byte(bad)); e == nil || e.Status != 400 {
			t.Fatalf("%s accepted", bad)
		}
	}
	if e := c.CheckSchema([]byte(reviewSchema)); e != nil {
		t.Fatalf("review schema refused: %v", e)
	}
}

// FR-031.3: a small schema that becomes very large with a copy for each $ref gets HTTP 400.
func TestFR031_3_SchemaThatGrows(t *testing.T) {
	var defs []string
	for i := range 20 {
		defs = append(defs, fmt.Sprintf(`"a%d":{"type":"object","properties":{"x":{"$ref":"#/$defs/a%d"},"y":{"$ref":"#/$defs/a%d"}}}`, i, i+1, i+1))
	}
	s := `{"$ref":"#/$defs/a0","$defs":{` + strings.Join(append(defs, `"a20":{"type":"string"}`), ",") + `}}`
	start := time.Now()
	if e := (&Codex{}).CheckSchema([]byte(s)); e == nil || e.Status != 400 || !strings.Contains(e.Message, "too large") {
		t.Fatalf("%+v", e)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %s", d)
	}
	long := strings.Repeat("x", 50<<10)
	s = `{"type":"object","properties":{"k":{"$ref":"#/$defs/a"}`
	for i := range 100 {
		s += fmt.Sprintf(`,"k%d":{"$ref":"#/$defs/a"}`, i)
	}
	s += `},"$defs":{"a":{"type":"string","description":"` + long + `"}}}`
	if e := (&Codex{}).CheckSchema([]byte(s)); e == nil || !strings.Contains(e.Message, "too large") {
		t.Fatalf("%+v", e)
	}
}
