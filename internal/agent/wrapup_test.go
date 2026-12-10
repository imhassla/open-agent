package agent

import (
	"context"
	"fmt"
	"testing"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/llm"
)

// A WrapUp role that keeps gathering is told to stop at wrapUpPressure, and
// when the steps run out anyway the last call writes the report — the run
// does not end on its last tool output.
func TestWrapUpWritesFinalReport(t *testing.T) {
	for _, final := range []string{
		"## Report\nfacts [1]",
		"<｜DSML｜ calls>\n<｜DSML｜ invoke name=\"final_answer\">\n## Report\nfacts [1]\n</｜DSML｜ parameter>\n</｜DSML｜ invoke>",
	} {
		reg := NewRegistry()
		reg.Register(Tool{Def: schema("look", "look something up", obj(props{"q": str("query")}, "q")),
			Handler: func(context.Context, map[string]any) (string, error) { return "a fact", nil }})
		d := &optsDoer{}
		d.fn = func(call int) *llm.Response {
			msgs := d.got[call]
			if msgs[len(msgs)-1].Content == finalReportNote {
				return &llm.Response{Message: llm.Message{Role: "assistant", Content: final}}
			}
			tc := llm.ToolCall{ID: "c" + string(rune('a'+call)), Type: "function"}
			tc.Function.Name, tc.Function.Arguments = "look", fmt.Sprintf(`{"q":"more %d"}`, call)
			return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{tc}}}
		}
		a := &Agent{Client: d, Registry: reg, MaxSteps: 10, WrapUp: true}
		res, err := a.Run(context.Background(), "research it")
		if err != nil {
			t.Fatal(err)
		}
		if res.Answer != "## Report\nfacts [1]" || !res.Stopped || res.StopReason != "max_steps" {
			t.Fatalf("result = %+v, want the final report (stopped at max_steps)", res)
		}
		noted := 0
		for _, m := range d.got[len(d.got)-1] {
			if m.Content == wrapUpNote {
				noted++
			}
		}
		if noted != 1 {
			t.Fatalf("wrap-up note sent %d times, want once", noted)
		}
	}

	// Off: the old salvage.
	d := &optsDoer{fn: func(call int) *llm.Response {
		tc := llm.ToolCall{ID: "x", Type: "function"}
		tc.Function.Name, tc.Function.Arguments = "final_answer_missing", `{}`
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Let me search more.", ToolCalls: []llm.ToolCall{tc}}}
	}}
	a := &Agent{Client: d, Registry: NewRegistry(), MaxSteps: 3}
	res, _ := a.Run(context.Background(), "research it")
	if res.Answer == "## Report\nfacts [1]" || len(d.got) != 3 {
		t.Fatalf("WrapUp off changed the run: %d calls, answer %q", len(d.got), res.Answer)
	}
}

// Under a cost cap the report is written while it still fits (reportReserve):
// the run ends with the report and never spends past --max-cost.
func TestWrapUpReportsWithinCostCap(t *testing.T) {
	reg := NewRegistry()
	reg.Register(Tool{Def: schema("look", "look something up", obj(props{"q": str("query")}, "q")),
		Handler: func(context.Context, map[string]any) (string, error) { return "a fact", nil }})
	d := &optsDoer{}
	d.fn = func(call int) *llm.Response {
		msgs := d.got[call]
		if msgs[len(msgs)-1].Content == finalReportNote {
			return &llm.Response{Usage: llm.Usage{Cost: 0.0005}, Message: llm.Message{Role: "assistant", Content: "## Report"}}
		}
		tc := llm.ToolCall{ID: fmt.Sprintf("c%d", call), Type: "function"}
		tc.Function.Name, tc.Function.Arguments = "look", fmt.Sprintf(`{"q":"more %d"}`, call)
		return &llm.Response{Usage: llm.Usage{Cost: 0.003}, Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{tc}}}
	}
	bud := budget.New(100, 0, 0.01, 0)
	a := &Agent{Client: d, Registry: reg, Budget: bud, WrapUp: true}
	res, err := a.Run(context.Background(), "research it")
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "## Report" || res.StopReason != "max_cost" {
		t.Fatalf("result = %+v, want the report written before the cap", res)
	}
	if bud.CostUSD() > 0.01 {
		t.Fatalf("spent $%.4f past the $0.01 cap", bud.CostUSD())
	}
}
