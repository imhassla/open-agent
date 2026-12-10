package agent

import (
	"encoding/json"
	"testing"
)

func TestDSMLCalls(t *testing.T) {
	sole := func(tool string) string {
		if tool == "final_answer" {
			return "answer"
		}
		return ""
	}
	cases := []struct {
		name, in, text, tool, key, val string
	}{
		{"full markup",
			"Done.\n<｜DSML｜function_calls>\n<｜DSML｜invoke name=\"final_answer\">\n<｜DSML｜parameter name=\"answer\" string=\"true\">## Report\nbody</｜DSML｜parameter>\n</｜DSML｜invoke>\n</｜DSML｜function_calls>",
			"Done.", "final_answer", "answer", "## Report\nbody"},
		{"lost parameter tag (seen live)",
			"Verified.\n\n<｜DSML｜ calls>\n<｜DSML｜ invoke name=\"final_answer\">\n## Latest\n| a | b |\n</｜DSML｜ parameter>\n</｜DSML｜ invoke>\n</｜DSML｜ calls>",
			"Verified.", "final_answer", "answer", "## Latest\n| a | b |"},
		{"json parameter",
			"<｜DSML｜function_calls><｜DSML｜invoke name=\"read_file\"><｜DSML｜parameter name=\"path\" string=\"true\">a.go</｜DSML｜parameter><｜DSML｜parameter name=\"start\" string=\"false\">10</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜function_calls>",
			"", "read_file", "path", "a.go"},
	}
	for _, c := range cases {
		text, calls, ok := dsmlCalls(c.in, sole)
		if !ok || len(calls) != 1 {
			t.Fatalf("%s: ok=%v calls=%d", c.name, ok, len(calls))
		}
		var args map[string]any
		if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
			t.Fatal(err)
		}
		if text != c.text || calls[0].Function.Name != c.tool || args[c.key] != c.val {
			t.Fatalf("%s: text %q tool %q args %v", c.name, text, calls[0].Function.Name, args)
		}
		if c.tool == "read_file" && args["start"] != float64(10) {
			t.Fatalf("string=\"false\" should decode JSON, got %#v", args["start"])
		}
	}
	if _, _, ok := dsmlCalls("plain answer, no markup", sole); ok {
		t.Fatal("plain text parsed as a call")
	}
	if _, _, ok := dsmlCalls("<｜DSML｜invoke name=\"bash\">ls</｜DSML｜invoke>", sole); ok {
		t.Fatal("a call without parameters for a tool with several/no required params must not be guessed")
	}
}
