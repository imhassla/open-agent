package agent

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

type optsDoer struct {
	mu    sync.Mutex
	got   [][]llm.Message
	temps []float64
	fn    func(call int) *llm.Response
}

func (d *optsDoer) Chat(_ context.Context, msgs []llm.Message, o llm.ChatOptions) (*llm.Response, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.got = append(d.got, append([]llm.Message(nil), msgs...))
	d.temps = append(d.temps, o.Temperature)
	return d.fn(len(d.got) - 1), nil
}

func (d *optsDoer) ChatStream(ctx context.Context, msgs []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return d.Chat(ctx, msgs, o)
}

func (d *optsDoer) Embed(context.Context, string, []string) ([][]float32, error) { return nil, nil }

func loopResp() *llm.Response {
	return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Let me go. Let me go."}, FinishReason: llm.FinishRepetition}
}

// A looping reply is dropped from the history, the step is re-issued with a
// note at warmer sampling, and the run goes on; the abandoned stream is
// still billed.
func TestLoopingReplyIsDroppedAndRetried(t *testing.T) {
	d := &optsDoer{fn: func(call int) *llm.Response {
		if call == 0 {
			return loopResp()
		}
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "done"}, Usage: llm.Usage{PromptTokens: 5, CompletionTokens: 1, TotalTokens: 6}}
	}}
	a := &Agent{Client: d, Model: "deepseek/deepseek-v4", Registry: NewRegistry(), MaxSteps: 5, Temperature: -1}
	res, err := a.Run(context.Background(), "parse kk2.pcap")
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "done" || res.Stopped {
		t.Fatalf("result = %+v, want the retried answer", res)
	}
	second := d.got[1]
	if last := second[len(second)-1]; last.Role != "user" || last.Content != loopNote {
		t.Fatalf("retry ended with %s %q, want the loop note", last.Role, last.Content)
	}
	for _, m := range second {
		if strings.Contains(m.Content, "Let me go.") {
			t.Fatal("the looping reply stayed in the history")
		}
	}
	if d.temps[0] != -1 || d.temps[1] != loopRetryTemp {
		t.Fatalf("temperatures = %v, want greedy then %v", d.temps, loopRetryTemp)
	}
	if res.TotalTokens <= 6 {
		t.Fatalf("tokens = %d: the abandoned reply was not billed", res.TotalTokens)
	}
}

// A model that keeps looping ends the turn with a partial, not a spin.
func TestLoopingEveryTimeStops(t *testing.T) {
	d := &optsDoer{fn: func(int) *llm.Response { return loopResp() }}
	a := &Agent{Client: d, Registry: NewRegistry(), MaxSteps: 20}
	res, err := a.Run(context.Background(), "parse kk2.pcap")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Stopped || res.StopReason != "repetition" {
		t.Fatalf("result = %+v, want a repetition partial", res)
	}
	if len(d.got) != maxLoopRetries+1 {
		t.Fatalf("%d calls, want %d", len(d.got), maxLoopRetries+1)
	}
}
