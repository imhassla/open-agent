package agent

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func strictSchema(closed bool) map[string]any {
	s := map[string]any{"properties": map[string]any{
		"path":  map[string]any{"type": "string"},
		"items": map[string]any{"type": "array"},
	}}
	if closed {
		s["additionalProperties"] = false
	}
	return s
}

func TestDropUnknownArgsClosedSchema(t *testing.T) {
	in := map[string]any{"path": "a.pdf", "bogus": 1, "alpha": true}
	got, dropped := dropUnknownArgs(in, strictSchema(true))
	if !reflect.DeepEqual(got, map[string]any{"path": "a.pdf"}) {
		t.Fatalf("kept = %#v", got)
	}
	if !reflect.DeepEqual(dropped, []string{"alpha", "bogus"}) {
		t.Fatalf("dropped = %#v", dropped)
	}
	if len(in) != 3 {
		t.Fatalf("input mutated: %#v", in)
	}
}

func TestDropUnknownArgsLeavesOpenSchemas(t *testing.T) {
	in := map[string]any{"path": "a", "bogus": 1}
	for name, schema := range map[string]map[string]any{
		"no additionalProperties": strictSchema(false),
		"additionalProperties true": {"additionalProperties": true,
			"properties": map[string]any{"path": map[string]any{}}},
		"closed but no properties": {"additionalProperties": false},
		"nil schema":               nil,
	} {
		got, dropped := dropUnknownArgs(in, schema)
		if len(dropped) != 0 || !reflect.DeepEqual(got, in) {
			t.Errorf("%s: got %#v dropped %#v", name, got, dropped)
		}
	}
}

func TestRepairArgsDropsThenCoerces(t *testing.T) {
	got, dropped := repairArgs(map[string]any{
		"items": `[1,2]`, "path": "", "bogus": "x",
	}, strictSchema(true))
	// bogus dropped, stringified array parsed, empty optional "path" removed.
	if !reflect.DeepEqual(got, map[string]any{"items": []any{float64(1), float64(2)}}) {
		t.Fatalf("got %#v", got)
	}
	if !reflect.DeepEqual(dropped, []string{"bogus"}) {
		t.Fatalf("dropped %#v", dropped)
	}
}

func TestNoteDropped(t *testing.T) {
	if out, err := noteDropped("ok", nil, nil); out != "ok" || err != nil {
		t.Fatalf("no-op changed result: %q %v", out, err)
	}
	out, err := noteDropped("ok", nil, []string{"bogus"})
	if err != nil || !strings.HasPrefix(out, "ok\n") || !strings.Contains(out, "bogus") {
		t.Fatalf("success note: %q %v", out, err)
	}
	base := errors.New("boom")
	_, err = noteDropped("", base, []string{"a", "b"})
	if !errors.Is(err, base) || !strings.Contains(err.Error(), "a, b") {
		t.Fatalf("error note: %v", err)
	}
}
