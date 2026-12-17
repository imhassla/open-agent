package agent

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestDeclinedMutationIsNotApplied(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, name := range []string{"write_file", "go_replace_func"} {
		t.Run(name, func(t *testing.T) {
			r := CoreTools()
			GateEdits(r, func(string, string) bool { return false })
			GateCommands(r, func(string) bool { return false })
			trace := &recEmitter{}
			d := &optsDoer{fn: func(i int) *llm.Response {
				if i < 3 {
					return callRespNamed(fmt.Sprint(i), name, `{"path":"new.txt","content":"test"}`)
				}
				return finalResp("skipped")
			}}
			a := &Agent{Client: d, Registry: r, Emit: trace, RequireApply: true, MaxSteps: 6}
			res, err := a.Send(context.Background(), "try")
			if err != nil || res.Applied || res.EditsApplied != 0 || res.Steps != 4 || a.applyNudges != 0 || len(a.ToolErrors) > 0 {
				t.Fatalf("declined edit counted or requested again: %+v %v", res, err)
			}
			if _, err := os.Stat("new.txt"); !os.IsNotExist(err) {
				t.Fatal("unexpected file")
			}
			count := 0
			for _, e := range trace.events {
				if e.Kind == "toolres" {
					count++
					if !strings.Contains(e.Text, "declined") || e.Tool.Err {
						t.Fatalf("bad event %+v", e)
					}
				}
			}
			if count != 3 {
				t.Fatalf("got %d results", count)
			}
			next := &Agent{Registry: r}
			next.LoadHistory(a.Transcript())
			if next.carriedApplied {
				t.Fatal("declined edit counted on resume")
			}
		})
	}
}

func TestLoadHistoryConditionalEdits(t *testing.T) {
	a := &Agent{Registry: CoreTools()}
	write := callRespNamed("w", "go_fmt", `{"write":true}`).Message.ToolCalls[0]
	read := callRespNamed("r", "go_fmt", `{"write":false}`).Message.ToolCalls[0]
	prior := []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{write, read}},
		{Role: "tool", Name: "go_fmt", ToolCallID: "r", Content: "formatted source"},
		{Role: "tool", Name: "go_fmt", ToolCallID: "w", Content: rejectMsg("x.go")},
	}
	a.LoadHistory(prior)
	if a.carriedApplied {
		t.Fatal("preview and declined write counted as applied")
	}
	prior[2].Content = "formatted x.go"
	a.LoadHistory(prior)
	if !a.carriedApplied {
		t.Fatal("missed successful write")
	}
}
