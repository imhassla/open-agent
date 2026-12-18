package main

import (
	"strings"
	"testing"
)

func TestReplayProviderAndPromptCache(t *testing.T) {
	const trace = `{"Kind":"step","Step":1,"Model":"m","Tokens":120,"PromptTokens":100,"CachedTokens":70,"Provider":"StepFun"}
{"Kind":"llm","Phase":"plan","Model":"m","Tokens":30,"PromptTokens":20,"Provider":"Tenstorrent"}
{"Kind":"step","Step":2,"Model":"m","Tokens":3}
{"Kind":"toolres","Text":"bash ok","Tool":{"Output":"large output omitted","Diff":"not displayed"}}
`
	var out strings.Builder
	st := renderTrace(strings.NewReader(trace), &out, "test")
	for _, part := range []string{"StepFun", "70/100", "Tenstorrent", "0/20", "  step 2 (m · 3 tok · ~$0.0000)\n", "bash ok"} {
		if !strings.Contains(out.String(), part) {
			t.Errorf("missing %q in %s", part, out.String())
		}
	}
	if strings.Contains(out.String(), "large output") || strings.Contains(out.String(), "not displayed") || st.tokens != 153 || st.cached != 70 || st.steps != 2 {
		t.Fatalf("unexpected replay: %s %+v", out.String(), st)
	}
}

func TestProviderSummaryParallelAndLegacy(t *testing.T) {
	const trace = `{"Kind":"step","TaskID":"a","Provider":"P","ElapsedMS":500,"PromptTokens":80,"CachedTokens":40,"Cost":0.01}
{"Kind":"step","TaskID":"b","Provider":"P","ElapsedMS":400,"PromptTokens":20,"CachedTokens":20,"Cost":0.02}
{"Kind":"step","Provider":"P","CachedTokens":100}
{"Kind":"llm","Phase":"plan","Cost":0.04}
{"Kind":"task","Text":"done","Cost":0.03}
`
	var out strings.Builder
	st := renderTrace(strings.NewReader(trace), &out, "test")
	sum := st.providerSummary()
	for _, part := range []string{"900ms*", "60%", "0.0300", "unknown", "0.0400", "—"} {
		if !strings.Contains(sum, part) {
			t.Errorf("missing %q in %s", part, sum)
		}
	}
	if st.providers["P"].calls != 3 || st.providers["unknown"].calls != 1 {
		t.Fatal(sum)
	}
}

func TestReplayShellFailure(t *testing.T) {
	const trace = `{"Kind":"toolres","Text":"bash ok 44ch","Tool":{"Err":true,"Exit":7,"Output":"hidden"}}
{"Kind":"toolres","Text":"bash ok 22ch","Tool":{"Err":true}}
{"Kind":"toolres","Text":"bash ok 8ch"}
{"Kind":"toolres","Text":"bash ERROR: timeout","Tool":{"Err":true}}
`
	var out strings.Builder
	renderTrace(strings.NewReader(trace), &out, "test")
	want := "    ✗ bash failed (exit 7)\n    ✗ bash failed\n      bash ok 8ch\n    ✗ bash ERROR: timeout\n"
	if out.String() != want {
		t.Errorf("replayed shell statuses %q, want %q", out.String(), want)
	}
}
