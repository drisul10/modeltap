package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Value is a JSON value to check, with the index of its schema.
type Value struct {
	Schema int             `json:"schema"`
	JSON   json.RawMessage `json:"json"`
}

// Problem is the first schema that does not compile, or the first value that fails its schema.
type Problem struct {
	Index   int    `json:"index"`
	InValue bool   `json:"in_value"` // Index counts the values and not the schemas
	Msg     string `json:"msg"`
}

type schemaInput struct {
	Schemas []json.RawMessage `json:"schemas"`
	Values  []Value           `json:"values"`
}

// CheckSchemas compiles the schemas and checks each value against its schema. It returns nil when all is well.
// The error says that the check itself did not work, for example because it took too long.
func CheckSchemas(ctx context.Context, schemas []json.RawMessage, values []Value) (*Problem, error) {
	in, err := json.Marshal(schemaInput{schemas, values})
	if err != nil {
		return nil, err
	}
	var p *Problem
	err = run(ctx, "schema", schemaTime, in, &p)
	return p, err
}

func schemaJob(b []byte) (any, error) {
	var in schemaInput
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	compiled := make([]*jsonschema.Schema, len(in.Schemas))
	for i, s := range in.Schemas {
		sch, err := compile(s)
		if err != nil {
			return &Problem{Index: i, Msg: err.Error()}, nil
		}
		compiled[i] = sch
	}
	for i, v := range in.Values {
		inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(v.JSON))
		if err != nil {
			return nil, err
		}
		if err := compiled[v.Schema].Validate(inst); err != nil {
			return &Problem{Index: i, InValue: true, Msg: err.Error()}, nil
		}
	}
	return (*Problem)(nil), nil
}

var errRef = errors.New("a $ref can only name a part of the same schema, so it starts with #")

// noLoader refuses every $ref to a file or a URL. The loader of the library opens local files, so a schema of
// a client could find out what the files of the owner hold (FR-049.2).
type noLoader struct{}

func (noLoader) Load(url string) (any, error) { return nil, errRef }

// localRefs finds the references that the library does not follow, for example in a definition that nothing uses. The CLI
// gets the same schema and can treat them in another way. A property with the name $ref has a schema and no text.
func localRefs(v any) error {
	switch v := v.(type) {
	case map[string]any:
		for name, val := range v {
			if s, ok := val.(string); ok && (name == "$ref" || name == "$dynamicRef" || name == "$recursiveRef") && !strings.HasPrefix(s, "#") {
				return errRef
			}
			if err := localRefs(val); err != nil {
				return err
			}
		}
	case []any:
		for _, val := range v {
			if err := localRefs(val); err != nil {
				return err
			}
		}
	}
	return nil
}

func compile(schema json.RawMessage) (sch *jsonschema.Schema, err error) {
	defer func() {
		if r := recover(); r != nil { // for example a number that is too large for the library
			err = fmt.Errorf("the schema cannot be used: %v", r)
		}
	}()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
	if err != nil {
		return nil, err
	}
	if err := localRefs(doc); err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(noLoader{})
	if err := c.AddResource("input.json", doc); err != nil {
		return nil, err
	}
	return c.Compile("input.json")
}
