package codex

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"modeltap/internal/api"
)

// refused are the JSON schema keywords that the strict form of codex cannot express (FR-031.3).
var refused = []string{"allOf", "oneOf", "not", "if", "then", "else", "patternProperties", "propertyNames",
	"unevaluatedProperties", "unevaluatedItems", "dependentRequired", "dependentSchemas", "dependencies",
	"contains", "minContains", "maxContains", "minProperties", "maxProperties", "prefixItems", "$dynamicRef", "$recursiveRef"}

// shape tells how to turn a value of the strict schema back into a value of the client schema.
type shape struct {
	kind     string            // "scalar", "object", "array", "json", "any"
	props    map[string]*shape // object
	optional map[string]bool   // object: properties that the client schema does not require
	items    *shape            // array
	branches []*shape          // any (anyOf)
}

// strictSchema converts a client reply schema to the strict form that codex requires (FR-031.1):
// every property required, optional properties nullable, additionalProperties false on every
// object, and objects without listed properties as JSON text fields. A root that is not an object
// with properties goes into the property "value".
type strictSchema struct {
	Schema []byte
	shape  *shape
	wrap   bool
}

// schemaError is a keyword or form that the strict form cannot express (FR-031.3).
type schemaError struct{ msg string }

func (e *schemaError) Error() string { return e.msg }

// maxNodes and maxExpanded limit the strict schema. Each $ref becomes a copy of its target, so a small schema can
// grow without end.
const (
	maxNodes    = 10000
	maxExpanded = 1 << 20
)

type converter struct {
	root     map[string]any
	depth    int
	nodes    int
	expanded int            // bytes of all copied $ref targets
	sizes    map[string]int // bytes of each $ref target
}

// copied counts a $ref target that the strict schema gets a copy of.
func (c *converter) copied(ref string, target any) error {
	n, ok := c.sizes[ref]
	if !ok {
		b, _ := json.Marshal(target)
		n = len(b)
		if c.sizes == nil {
			c.sizes = map[string]int{}
		}
		c.sizes[ref] = n
	}
	if c.expanded += n; c.expanded > maxExpanded {
		return errTooLarge
	}
	return nil
}

var errTooLarge = &schemaError{"the reply schema is too large for codex models, because each $ref becomes a copy of its target"}

func newStrict(client []byte) (*strictSchema, error) {
	var root any
	if err := json.Unmarshal(client, &root); err != nil {
		return nil, &schemaError{"the reply schema is not JSON"}
	}
	rm, _ := root.(map[string]any)
	c := &converter{root: rm}
	node, sh, err := c.node(root)
	if err != nil {
		return nil, err
	}
	s := &strictSchema{shape: sh}
	if sh.kind != "object" {
		s.wrap = true
		node = map[string]any{"type": "object", "properties": map[string]any{"value": node}, "required": []string{"value"}, "additionalProperties": false}
	}
	if m, ok := node.(map[string]any); ok {
		delete(m, "$schema")
		delete(m, "$defs")
		delete(m, "definitions")
	}
	s.Schema, _ = json.Marshal(node)
	return s, nil
}

func (c *converter) node(n any) (any, *shape, error) {
	c.depth++
	defer func() { c.depth-- }()
	if c.depth > 64 {
		return nil, nil, &schemaError{"the reply schema is nested too deep or has a recursive $ref"}
	}
	if c.nodes++; c.nodes > maxNodes {
		return nil, nil, errTooLarge
	}
	switch v := n.(type) {
	case bool:
		if !v {
			return nil, nil, &schemaError{"the reply schema has the schema false"}
		}
		return jsonText(nil), &shape{kind: "json"}, nil
	case map[string]any:
		return c.object(v)
	}
	return nil, nil, &schemaError{"the reply schema has a value that is not a schema"}
}

func jsonText(desc any) map[string]any {
	d := "JSON text of the value"
	if s, ok := desc.(string); ok && s != "" {
		d = s + " (JSON text)"
	}
	return map[string]any{"type": "string", "description": d}
}

// copyKeys copies the keywords of n that the strict form keeps as they are.
func copyKeys(n map[string]any, skip ...string) map[string]any {
	out := map[string]any{}
	for k, v := range n {
		out[k] = v
	}
	for _, k := range append(skip, "$schema", "$id", "$defs", "definitions", "$comment") {
		delete(out, k)
	}
	return out
}

func (c *converter) object(n map[string]any) (any, *shape, error) {
	for _, k := range refused {
		if _, ok := n[k]; ok {
			return nil, nil, &schemaError{fmt.Sprintf("the reply schema uses the keyword %q, which codex models cannot follow", k)}
		}
	}
	if ref, ok := n["$ref"].(string); ok {
		target, err := c.resolve(ref)
		if err != nil {
			return nil, nil, err
		}
		if err := c.copied(ref, target); err != nil {
			return nil, nil, err
		}
		return c.node(target)
	}
	if branches, ok := n["anyOf"].([]any); ok {
		out := copyKeys(n, "anyOf")
		sh := &shape{kind: "any"}
		var conv []any
		for _, b := range branches {
			bn, bs, err := c.node(b)
			if err != nil {
				return nil, nil, err
			}
			conv = append(conv, bn)
			sh.branches = append(sh.branches, bs)
		}
		out["anyOf"] = conv
		return out, sh, nil
	}
	types, nullable, err := typesOf(n)
	if err != nil {
		return nil, nil, err
	}
	var out map[string]any
	var sh *shape
	switch {
	case len(types) == 1 && types[0] == "object", len(types) == 0 && n["properties"] != nil:
		props, _ := n["properties"].(map[string]any)
		if len(props) == 0 {
			out, sh = jsonText(n["description"]), &shape{kind: "json"} // FR-031.1: an object without listed properties
			break
		}
		out, sh, err = c.properties(n, props)
		if err != nil {
			return nil, nil, err
		}
	case len(types) == 1 && types[0] == "array":
		out = copyKeys(n, "items")
		sh = &shape{kind: "array"}
		items, ok := n["items"]
		if !ok {
			items = true
		}
		in, is, err := c.node(items)
		if err != nil {
			return nil, nil, err
		}
		out["items"], sh.items = in, is
	case len(types) == 0 && n["enum"] == nil && n["const"] == nil:
		out, sh = jsonText(n["description"]), &shape{kind: "json"} // any value
	default:
		for _, t := range types {
			if t == "object" || t == "array" {
				return nil, nil, &schemaError{"the reply schema has a type list with an object or an array, which codex models cannot follow"}
			}
		}
		out, sh = copyKeys(n), &shape{kind: "scalar"}
	}
	if nullable {
		return makeNullable(out), sh, nil
	}
	return out, sh, nil
}

func (c *converter) properties(n, props map[string]any) (map[string]any, *shape, error) {
	out := copyKeys(n, "properties", "required", "additionalProperties")
	out["type"] = "object"
	req := map[string]bool{}
	if rs, ok := n["required"].([]any); ok {
		for _, r := range rs {
			if s, ok := r.(string); ok {
				req[s] = true
			}
		}
	}
	sh := &shape{kind: "object", props: map[string]*shape{}, optional: map[string]bool{}}
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	np := map[string]any{}
	for _, name := range names {
		pn, ps, err := c.node(props[name])
		if err != nil {
			return nil, nil, err
		}
		if !req[name] {
			pn = makeNullable(pn) // FR-031.1: optional properties become nullable
			sh.optional[name] = true
		}
		np[name], sh.props[name] = pn, ps
	}
	out["properties"] = np
	out["required"] = names
	out["additionalProperties"] = false
	return out, sh, nil
}

// typesOf returns the types of a schema without "null", and whether "null" was one of them.
func typesOf(n map[string]any) ([]string, bool, error) {
	var types []string
	switch t := n["type"].(type) {
	case nil:
	case string:
		types = []string{t}
	case []any:
		for _, x := range t {
			s, ok := x.(string)
			if !ok {
				return nil, false, &schemaError{"the reply schema has a type that is not a string"}
			}
			types = append(types, s)
		}
	default:
		return nil, false, &schemaError{"the reply schema has a type that is not a string"}
	}
	nullable := false
	var out []string
	for _, t := range types {
		if t == "null" {
			nullable = true
		} else {
			out = append(out, t)
		}
	}
	if len(out) == 0 && nullable {
		out = []string{"null"}
		nullable = false
	}
	return out, nullable, nil
}

func makeNullable(n any) any {
	m, ok := n.(map[string]any)
	if !ok {
		return map[string]any{"anyOf": []any{n, map[string]any{"type": "null"}}}
	}
	if e, ok := m["enum"].([]any); ok {
		m["enum"] = append(e, nil)
	}
	switch t := m["type"].(type) {
	case string:
		if t != "null" {
			m["type"] = []any{t, "null"}
		}
		return m
	case []any:
		for _, x := range t {
			if x == "null" {
				return m
			}
		}
		m["type"] = append(t, "null")
		return m
	}
	if a, ok := m["anyOf"].([]any); ok {
		m["anyOf"] = append(a, map[string]any{"type": "null"})
		return m
	}
	return map[string]any{"anyOf": []any{m, map[string]any{"type": "null"}}}
}

func (c *converter) resolve(ref string) (any, error) {
	for _, prefix := range []string{"#/$defs/", "#/definitions/"} {
		if name, ok := strings.CutPrefix(ref, prefix); ok && c.root != nil {
			defs, _ := c.root[strings.Trim(prefix[1:], "/")].(map[string]any)
			if d, ok := defs[name]; ok {
				return d, nil
			}
		}
	}
	return nil, &schemaError{fmt.Sprintf("the reply schema has the $ref %q, which modeltap cannot resolve for codex models", ref)}
}

// Back turns the reply of the strict schema into a reply of the client schema (FR-031.2): it drops
// the null values of optional properties and parses the JSON text fields.
func (s *strictSchema) Back(reply []byte) ([]byte, error) {
	var v any
	if err := json.Unmarshal(reply, &v); err != nil {
		return nil, fmt.Errorf("the reply is not JSON: %w", err)
	}
	if s.wrap {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("the reply is not a JSON object")
		}
		v = m["value"]
	}
	out, err := back(v, s.shape)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func back(v any, sh *shape) (any, error) {
	switch sh.kind {
	case "json":
		s, ok := v.(string)
		if !ok {
			return v, nil
		}
		var out any
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			return nil, fmt.Errorf("a JSON text field does not hold JSON: %v", err)
		}
		return out, nil
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			return v, nil
		}
		for name, ps := range sh.props {
			pv, present := m[name]
			if !present {
				continue
			}
			if pv == nil && sh.optional[name] {
				delete(m, name)
				continue
			}
			bv, err := back(pv, ps)
			if err != nil {
				return nil, err
			}
			m[name] = bv
		}
		return m, nil
	case "array":
		a, ok := v.([]any)
		if !ok {
			return v, nil
		}
		for i := range a {
			bv, err := back(a[i], sh.items)
			if err != nil {
				return nil, err
			}
			a[i] = bv
		}
		return a, nil
	case "any":
		for _, b := range sh.branches {
			if fits(v, b) {
				return back(v, b)
			}
		}
	}
	return v, nil
}

// fits reports whether a value can belong to a branch of an anyOf.
func fits(v any, sh *shape) bool {
	switch v.(type) {
	case map[string]any:
		return sh.kind == "object"
	case []any:
		return sh.kind == "array"
	case string:
		return sh.kind == "json" || sh.kind == "scalar"
	}
	return sh.kind == "scalar"
}

// CheckSchema converts the reply schema before the queue and refuses the keywords that the strict
// form cannot express with HTTP 400 (FR-031.3).
func (c *Codex) CheckSchema(schema []byte) *api.Error {
	if _, err := newStrict(schema); err != nil {
		return api.Errorf(400, api.InvalidRequest, "%s", err.Error())
	}
	return nil
}
