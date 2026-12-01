package agent

import (
	"reflect"
	"testing"
)

func TestCoerceStringifiedArgs(t *testing.T) {
	schema := map[string]any{"properties": map[string]any{
		"name":      map[string]any{"type": "string"},
		"arguments": map[string]any{"type": "object"},
		"pages":     map[string]any{"type": []any{"array", "null"}},
		"note":      map[string]any{"type": "string"},
	}}

	// Stringified object → parsed object; stringified array → parsed array.
	got := coerceStringifiedArgs(map[string]any{
		"name":      "page_extract",
		"arguments": `{"doc":1,"pages":"1"}`,
		"pages":     `[1,2]`,
	}, schema)
	want := map[string]any{
		"name":      "page_extract",
		"arguments": map[string]any{"doc": float64(1), "pages": "1"},
		"pages":     []any{float64(1), float64(2)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("coerced = %#v, want %#v", got, want)
	}

	// A string property that happens to hold JSON stays a string (schema says string).
	in := map[string]any{"note": `{"not":"an object"}`, "name": "x"}
	if got := coerceStringifiedArgs(in, schema); !reflect.DeepEqual(got, in) {
		t.Fatalf("string-typed property was coerced: %#v", got)
	}
	// Shape mismatch (array text for an object property) is left alone.
	in = map[string]any{"arguments": `[1,2]`}
	if got := coerceStringifiedArgs(in, schema); !reflect.DeepEqual(got, in) {
		t.Fatalf("shape mismatch was coerced: %#v", got)
	}
	// Non-JSON string for an object property is left alone (server reports it).
	in = map[string]any{"arguments": `not json`}
	if got := coerceStringifiedArgs(in, schema); !reflect.DeepEqual(got, in) {
		t.Fatalf("non-JSON was altered: %#v", got)
	}
	// Caller's map is never mutated.
	orig := map[string]any{"arguments": `{"a":1}`}
	_ = coerceStringifiedArgs(orig, schema)
	if _, isStr := orig["arguments"].(string); !isStr {
		t.Fatal("input map was mutated")
	}
	// No schema → passthrough.
	if got := coerceStringifiedArgs(orig, map[string]any{}); !reflect.DeepEqual(got, orig) {
		t.Fatal("schema-less call altered args")
	}

	// Empty OPTIONAL values are dropped (null, "", [], {}); false/0 and
	// required properties are kept so the server can report them.
	sch := map[string]any{
		"required": []any{"name"},
		"properties": map[string]any{
			"name": map[string]any{"type": "string"}, "query": map[string]any{"type": "string"},
			"category": map[string]any{"type": "string"}, "flag": map[string]any{"type": "boolean"},
			"n": map[string]any{"type": "integer"}, "list": map[string]any{"type": "array"},
			"opts": map[string]any{"type": "object"},
		},
	}
	got = coerceStringifiedArgs(map[string]any{
		"name": "", "query": "", "category": nil, "flag": false, "n": float64(0), "list": []any{}, "opts": map[string]any{},
	}, sch)
	want = map[string]any{"name": "", "flag": false, "n": float64(0)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("empty-optional pruning = %#v, want %#v", got, want)
	}
}
