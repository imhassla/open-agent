package agent

import (
	"context"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

// A tool call cut at max_tokens (amazon/ergo-1.0: finish "tool_calls", native
// "length", arguments "{}") must NOT be executed: the step is retried with a
// doubled allowance, and the doubled allowance sticks for later steps.
func TestTruncatedToolCallRetriedWithLargerAllowance(t *testing.T) {
	var ran int
	reg := NewRegistry()
	reg.Register(Tool{
		Def: llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "write_file", Parameters: obj(props{"path": str("")})}},
		Handler: func(context.Context, map[string]any) (string, error) {
			ran++
			return "ok", nil
		},
	})
	var maxTok []int
	call := func(args string, finish string) *llm.Response {
		return &llm.Response{FinishReason: finish, Message: llm.Message{Role: "assistant",
			ToolCalls: []llm.ToolCall{{ID: "w", Type: "function", Function: llm.FunctionCall{Name: "write_file", Arguments: args}}}}}
	}
	n := 0
	a := &Agent{Client: optDoer{func(opt llm.ChatOptions) (*llm.Response, error) {
		maxTok = append(maxTok, opt.MaxTokens)
		n++
		switch n {
		case 1:
			return call("{}", "length"), nil // truncated
		case 2:
			return call(`{"path":"a.go"}`, "tool_calls"), nil
		default:
			return &llm.Response{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
		}
	}}, Registry: reg, MaxSteps: 10}
	res, err := a.Run(context.Background(), "write a.go")
	if err != nil {
		t.Fatal(err)
	}
	if ran != 1 {
		t.Errorf("write_file ran %d times, want 1 (the truncated call must be dropped)", ran)
	}
	if len(maxTok) != 3 || maxTok[0] != 8192 || maxTok[1] != 16384 || maxTok[2] != 16384 {
		t.Errorf("max_tokens per call = %v, want [8192 16384 16384]", maxTok)
	}
	if res.Answer != "done" {
		t.Errorf("answer = %q", res.Answer)
	}
}

// An empty completion cut at max_tokens (all reasoning, no text) is retried with
// more room — bounded, so a model that never fits still terminates.
func TestTruncatedEmptyAnswerRetriesAreBounded(t *testing.T) {
	var maxTok []int
	a := &Agent{Client: optDoer{func(opt llm.ChatOptions) (*llm.Response, error) {
		maxTok = append(maxTok, opt.MaxTokens)
		return &llm.Response{FinishReason: "length", Message: llm.Message{Role: "assistant"}}, nil
	}}, Registry: NewRegistry(), MaxSteps: 20}
	if _, err := a.Run(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if len(maxTok) < 3 || maxTok[1] != 16384 || maxTok[2] != 32768 {
		t.Fatalf("max_tokens per call = %v, want 8192 → 16384 → 32768 first", maxTok)
	}
	if len(maxTok) > 2+maxLengthRetries {
		t.Errorf("%d calls: truncation retries must be bounded by %d", len(maxTok), maxLengthRetries)
	}
}

// The worker's reasoning effort reaches every request, with the allowance raised
// so high-effort thinking doesn't crowd out the output.
func TestWorkerEffortReachesRequest(t *testing.T) {
	var got []llm.ChatOptions
	a := &Agent{Client: optDoer{func(opt llm.ChatOptions) (*llm.Response, error) {
		got = append(got, opt)
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
	}}, Registry: NewRegistry(), MaxSteps: 3, ReasoningEffort: "high"}
	if _, err := a.Run(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ReasoningEffort != "high" || got[0].MaxTokens != 16384 {
		t.Errorf("opts = %+v, want effort high with 16384 max_tokens", got)
	}
}

// A length-limited batch can have syntactically complete arguments despite a
// missing final call. None of its actions are safe to dispatch on exhaustion.
func TestLengthExhaustionNeverDispatchesTools(t *testing.T) {
	for _, format := range []string{"native", "dsml"} {
		t.Run(format, func(t *testing.T) {
			ran := 0
			reg := NewRegistry()
			reg.Register(Tool{Def: llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "write_file", Parameters: obj(props{"path": str("")})}}, Applies: true,
				Handler: func(context.Context, map[string]any) (string, error) { ran++; return "ok", nil }})
			a := &Agent{Registry: reg, MaxSteps: 6, Client: optDoer{func(llm.ChatOptions) (*llm.Response, error) {
				msg := llm.Message{Role: "assistant"}
				if format == "native" {
					msg.ToolCalls = []llm.ToolCall{{ID: "w", Type: "function", Function: llm.FunctionCall{Name: "write_file", Arguments: `{"path":"out.go"}`}}}
				} else {
					msg.Content = `<｜DSML｜invoke name="write_file"><｜DSML｜parameter name="path">out.go</｜DSML｜parameter>`
				}
				return &llm.Response{FinishReason: "length", Usage: llm.Usage{TotalTokens: 10, Cost: 0.001}, Message: msg}, nil
			}}}
			r, err := a.Run(context.Background(), "implement")
			if err != nil {
				t.Fatal(err)
			}
			if ran != 0 || r.EditsApplied != 0 || !r.Stopped || r.StopReason != "length" || r.Steps != maxLengthRetries+1 || r.TotalTokens != 10*r.Steps {
				t.Fatalf("dispatched=%d result=%+v", ran, r)
			}
		})
	}
}
