package agent

import (
	"context"
	"testing"
	"time"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestStepElapsed(t *testing.T) {
	for _, stream := range []bool{true, false} {
		em := &recEmitter{}
		a := &Agent{Streaming: stream, Registry: NewRegistry(), Emit: em, Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
			time.Sleep(3 * time.Millisecond)
			return &llm.Response{Provider: "P", Message: llm.Message{Role: "assistant", Content: "done"}}, nil
		}}}
		if _, err := a.Run(context.Background(), "test"); err != nil {
			t.Fatal(err)
		}
		steps := em.byKindPhase("step", "")
		if len(steps) != 1 || steps[0].ElapsedMS < 2 || steps[0].Provider != "P" {
			t.Fatalf("stream=%t steps=%+v", stream, steps)
		}
	}
}
