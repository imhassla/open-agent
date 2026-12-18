package main

import (
	"strings"
	"testing"
)

// TestReplayFirstEditMetric checks the one-shot replay metric: steps and cost
// accumulated BEFORE the first successful explicit edit, excluding the step
// that contains the edit.
func TestReplayFirstEditMetric(t *testing.T) {
	const trace = `{"Kind":"step","Step":1,"Model":"m","Tokens":10,"Cost":0.01}
{"Kind":"toolres","Text":"read_file ok 20ch"}
{"Kind":"step","Step":2,"Model":"m","Tokens":10,"Cost":0.02}
{"Kind":"toolres","Text":"edit_file ok 95ch"}
{"Kind":"step","Step":3,"Model":"m","Tokens":10,"Cost":0.04}
{"Kind":"toolres","Text":"write_file ok 10ch"}
`
	var out strings.Builder
	st := renderTrace(strings.NewReader(trace), &out, "test")
	if st.firstEditTool != "edit_file" {
		t.Fatalf("first edit = %+v, want edit_file", st)
	}
	if st.beforeEdit.calls != 1 {
		t.Errorf("firstEditSteps = %d, want 1 (step containing edit excluded)", st.beforeEdit.calls)
	}
	if diff := st.beforeEdit.cost - 0.01; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("firstEditCost = %v, want 0.01", st.beforeEdit.cost)
	}
	if !strings.Contains(st.editSummary(), "Before first explicit edit (edit_file) · steps 1 · ~$0.0100") {
		t.Errorf("missing first-edit line in %q", st.editSummary())
	}
}

// TestReplayFirstEditSkipsFailuresAndDeclined ensures failed and declined edit
// results are ignored, and the first later success is the one recorded.
func TestReplayFirstEditSkipsFailuresAndDeclined(t *testing.T) {
	const trace = `{"Kind":"step","Step":1,"Model":"m","Cost":0.01}
{"Kind":"toolres","Text":"edit_file ERROR: old_string not found"}
{"Kind":"toolres","Text":"write_file declined"}
{"Kind":"llm","Phase":"judge","Cost":0.25}
{"Kind":"step","Step":2,"Model":"m","Cost":0.02}
{"Kind":"toolres","Text":"read_file ok 50ch"}
{"Kind":"toolres","Text":"apply_patch ok 12ch"}
{"Kind":"toolres","Text":"edit_file ok 42ch"}
`
	var out strings.Builder
	st := renderTrace(strings.NewReader(trace), &out, "test")
	if st.firstEditTool != "apply_patch" {
		t.Fatalf("first edit = %+v, want apply_patch", st)
	}
	if st.beforeEdit.calls != 1 {
		t.Errorf("firstEditSteps = %d, want 1", st.beforeEdit.calls)
	}
	if diff := st.beforeEdit.cost - 0.01; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("firstEditCost = %v, want 0.01", st.beforeEdit.cost)
	}
}

// TestReplayFirstEditNone checks the no-recorded-edit line when a trace has no
// successful explicit edit (including old Text-only events).
func TestReplayFirstEditNone(t *testing.T) {
	const trace = `{"Kind":"step","Step":1,"Model":"m","Cost":0.01}
{"Kind":"toolres","Text":"bash ok 5ch"}
{"Kind":"toolres","Text":"go_replace_func ERROR: boom"}
`
	var out strings.Builder
	st := renderTrace(strings.NewReader(trace), &out, "test")
	if st.firstEditTool != "" {
		t.Fatalf("unexpected first edit: %+v", st)
	}
	if !strings.Contains(st.editSummary(), "No successful explicit edit recorded") {
		t.Errorf("missing no-recorded-edit line in %q", st.editSummary())
	}
}

// TestReplayFirstEditGoReplaceFunc covers go_replace_func and an edit in the
// very first step (zero prior steps/cost).
func TestReplayFirstEditGoReplaceFunc(t *testing.T) {
	const trace = `{"Kind":"step","Step":1,"Model":"m","Cost":0.03}
{"Kind":"toolres","Text":"go_replace_func ok 40ch"}
`
	var out strings.Builder
	st := renderTrace(strings.NewReader(trace), &out, "test")
	if st.firstEditTool != "go_replace_func" {
		t.Fatalf("first edit = %+v, want go_replace_func", st)
	}
	if st.beforeEdit.calls != 0 || st.beforeEdit.cost != 0 {
		t.Errorf("first edit before = %d steps / %v cost, want 0/0", st.beforeEdit.calls, st.beforeEdit.cost)
	}
	if !strings.Contains(st.editSummary(), "Before first explicit edit (go_replace_func) · steps 0 · ~$0.0000") {
		t.Errorf("missing first-edit line in %q", st.editSummary())
	}
}

// TestReplayFirstEditAcrossStepRestart checks that a new worker restarting its
// step counter at 1 still accumulates prior steps and cost before the edit.
func TestReplayFirstEditAcrossStepRestart(t *testing.T) {
	const trace = `{"Kind":"step","Step":1,"Model":"m","Cost":0.01}
{"Kind":"toolres","Text":"read_file ok 20ch"}
{"Kind":"step","Step":2,"Model":"m","Cost":0.02}
{"Kind":"toolres","Text":"read_file ok 30ch"}
{"Kind":"step","Step":1,"Model":"m","Cost":0.04}
{"Kind":"toolres","Text":"edit_file ok 95ch"}
`
	var out strings.Builder
	st := renderTrace(strings.NewReader(trace), &out, "test")
	if st.firstEditTool != "edit_file" {
		t.Fatalf("first edit = %+v, want edit_file", st)
	}
	if st.beforeEdit.calls != 2 {
		t.Errorf("firstEditSteps = %d, want 2", st.beforeEdit.calls)
	}
	if diff := st.beforeEdit.cost - 0.03; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("firstEditCost = %v, want 0.03", st.beforeEdit.cost)
	}
	if st.total.calls != 3 {
		t.Errorf("total steps = %d, want 3", st.total.calls)
	}
	if diff := st.total.cost - 0.07; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("total cost = %v, want 0.07", st.total.cost)
	}
	if !strings.Contains(st.editSummary(), "Before first explicit edit (edit_file) · steps 2 · ~$0.0300") {
		t.Errorf("missing first-edit line in %q", st.editSummary())
	}
}
