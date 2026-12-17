package agent

import (
	"context"
	"fmt"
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

func TestAnnouncesAction(t *testing.T) {
	for _, s := range []string{
		"Let me do it. I'll read the file (whole) and run bash to list msg types in kk2.pcap.",
		"Let me go. Let me read the file. I'll read 1-380. And bash inspect.",
		"The parser looks fine.\n\nNow I'll run the tests:",
		"Okay, let me check the capture again.",
		"Сейчас прочитаю файл и запущу tshark.",
		"Next, I will open decode.go",
	} {
		if !announcesAction(s) {
			t.Errorf("not an announcement: %q", s)
		}
	}
	for _, s := range []string{
		"Done: decode() now handles big-endian headers; all 14 tests pass.",
		"Fixed the offset bug in parser.go and verified with go test.",
		"Let me know if you want the CSV export too.",
		"I'll leave the config as is since the defaults match.\n" + strings.Repeat("More detail on the result. ", 30),
		"",
	} {
		if announcesAction(s) {
			t.Errorf("flagged as an announcement: %q", s)
		}
	}
}

// A reply that only announces its next step is re-prompted, not taken as
// the answer; one that keeps announcing ends as a no_action stop.
func TestNarrationIsNudged(t *testing.T) {
	d := &optsDoer{fn: func(call int) *llm.Response {
		if call == 0 {
			return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Let me read the file."}}
		}
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Read it: 3 message types."}}
	}}
	a := &Agent{Client: d, Registry: NewRegistry(), MaxSteps: 5, NudgeNarration: true}
	res, err := a.Run(context.Background(), "list msg types")
	if err != nil {
		t.Fatal(err)
	}
	if res.Answer != "Read it: 3 message types." || res.Stopped {
		t.Fatalf("result = %+v", res)
	}
	if last := d.got[1][len(d.got[1])-1]; last.Content != narrationNote {
		t.Fatalf("step 2 ended with %q, want the narration note", last.Content)
	}

	d = &optsDoer{fn: func(int) *llm.Response {
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Let me read the file."}}
	}}
	a = &Agent{Client: d, Registry: NewRegistry(), MaxSteps: 10, NudgeNarration: true}
	if res, _ = a.Run(context.Background(), "list msg types"); !res.Stopped || res.StopReason != "no_action" {
		t.Fatalf("result = %+v, want a no_action stop", res)
	}
	if len(d.got) != maxNarrationNudges+1 {
		t.Fatalf("%d calls, want %d", len(d.got), maxNarrationNudges+1)
	}

	// Off (ask role, DAG finalizers): the announcement is the answer.
	d = &optsDoer{fn: func(int) *llm.Response {
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Let me read the file."}}
	}}
	a = &Agent{Client: d, Registry: NewRegistry(), MaxSteps: 5}
	if res, _ = a.Run(context.Background(), "x"); res.Stopped || len(d.got) != 1 {
		t.Fatalf("with NudgeNarration off: %+v after %d calls", res, len(d.got))
	}
}

// Re-running a call whose earlier result was elided from the request is what
// the stub asks for — not a repeat to warn about or suppress.
func TestRepeatOfElidedResultIsNotALoop(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	big := strings.Repeat("x", elideMinBytes+100)
	call := func(id, args string) llm.Message {
		return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Function: llm.FunctionCall{Name: "read_file", Arguments: args}}}}
	}
	setup := func() *Agent {
		a := &Agent{}
		a.msgs = []llm.Message{{Role: "system"}, {Role: "user", Content: "go"}, call("c0", `{"path":"a"}`)}
		if _, repeated := a.noteRepeat("read_file", `{"path":"a"}`, big); repeated {
			t.Fatal("first call flagged")
		}
		a.msgs = append(a.msgs, llm.Message{Role: "tool", ToolCallID: "c0", Name: "read_file", Content: big})
		for i := 1; i <= 9; i++ {
			id := fmt.Sprintf("c%d", i)
			a.msgs = append(a.msgs, call(id, fmt.Sprintf(`{"path":"f%d"}`, i)),
				llm.Message{Role: "tool", ToolCallID: id, Name: "read_file", Content: big})
		}
		a.msgs = append(a.msgs, call("c10", `{"path":"a"}`))
		return a
	}

	old := elideMinContext
	defer func() { elideMinContext = old }()

	elideMinContext = 1 << 30 // nothing elided: the repeat is a repeat
	if _, repeated := setup().noteRepeat("read_file", `{"path":"a"}`, big); !repeated {
		t.Fatal("a repeat of a result still in the request was not noted")
	}

	elideMinContext = 1000 // c0's result is a stub now
	a := setup()
	if res, repeated := a.noteRepeat("read_file", `{"path":"a"}`, big); repeated || res != big {
		t.Fatal("re-reading an elided result was treated as a loop")
	}
	if stub := elideOldToolResults(a.msgs)[3].Content; !strings.Contains(stub, `(it was called with {"path":"a"})`) {
		t.Fatalf("stub = %q, want it to name the call", stub)
	}

	// Flash 1214 keeps old tool results visible by default (stable cached
	// prefix), so a repeat of one is still a repeat, not a re-read of a stub.
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	a = setup()
	a.Model = llm.DeepSeekCoder
	if _, repeated := a.noteRepeat("read_file", `{"path":"a"}`, big); !repeated {
		t.Fatal("Flash 1214 default: a repeat of a visible result was not noted")
	}
	if got := a.requestMessages()[3].Content; got != big {
		t.Fatalf("Flash 1214 default: old result was elided: %.60q", got)
	}

	// The explicit opt-out restores elision, so the repeat is a re-read again.
	t.Setenv("OPEN_AGENT_NO_ELIDE", "0")
	a = setup()
	a.Model = llm.DeepSeekCoder
	if res, repeated := a.noteRepeat("read_file", `{"path":"a"}`, big); repeated || res != big {
		t.Fatal("Flash 1214 with OPEN_AGENT_NO_ELIDE=0: re-reading an elided result was treated as a loop")
	}
	if got := a.requestMessages()[3].Content; !strings.HasPrefix(got, stubPrefix) {
		t.Fatalf("Flash 1214 with OPEN_AGENT_NO_ELIDE=0: old result was not elided: %.60q", got)
	}
}

// Compaction keeps the Send's request verbatim and the open plan, passes an
// earlier summary on whole, and forgets the repeat guard's memory.
func TestCompactKeepsTheGoal(t *testing.T) {
	var sent string
	a := &Agent{Client: &optsDoer{fn: func(int) *llm.Response {
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "SUMMARY"}}
	}}}
	a.sendInput = "analyse kk2.pcap and list every message type"
	old := summaryPrefix + strings.Repeat("found type 0x17 in frame 40. ", 200)
	a.msgs = []llm.Message{{Role: "system", Content: "SYS"}, {Role: "user", Content: old}, {Role: "user", Content: a.sendInput}}
	for i := range 10 {
		a.msgs = append(a.msgs, llm.Message{Role: "assistant", Content: fmt.Sprintf("a%d", i)}, llm.Message{Role: "user", Content: fmt.Sprintf("u%d", i)})
	}
	a.todos = []todoItem{{Content: "decode type 0x17", Status: "in_progress"}}
	a.repeats = map[string]repeatRec{"k": {}}
	if err := a.compact(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	d := a.Client.(*optsDoer)
	sent = d.got[0][1].Content
	if !strings.Contains(sent, strings.Repeat("found type 0x17 in frame 40. ", 200)) {
		t.Fatal("the earlier summary was cut before summarizing")
	}
	if a.msgs[1].Content != a.sendInput {
		t.Fatalf("msgs[1] = %q, want the request verbatim", a.msgs[1].Content)
	}
	if s := a.msgs[2].Content; !strings.HasPrefix(s, summaryPrefix) || !strings.Contains(s, "decode type 0x17") {
		t.Fatalf("msgs[2] = %q, want the summary with the open plan", s)
	}
	if a.repeats != nil {
		t.Fatal("repeat memory survived compaction")
	}
}

// A tool that fails after printing (a command that timed out) passes its
// output on with the error.
func TestToolErrorKeepsPartialOutput(t *testing.T) {
	reg := NewRegistry()
	reg.Register(Tool{Def: schema("scan", "s", obj(props{})), Handler: func(context.Context, map[string]any) (string, error) {
		return "host 10.0.0.5 up\nhost 10.0.0.9 up", fmt.Errorf("command timed out after 30s")
	}})
	d := &optsDoer{fn: func(call int) *llm.Response {
		if call == 0 {
			return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function", Function: llm.FunctionCall{Name: "scan", Arguments: "{}"}}}}}
		}
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "done"}}
	}}
	a := &Agent{Client: d, Registry: reg, MaxSteps: 4}
	if _, err := a.Run(context.Background(), "scan"); err != nil {
		t.Fatal(err)
	}
	got := d.got[1][len(d.got[1])-1].Content
	if !strings.HasPrefix(got, "ERROR: command timed out") || !strings.Contains(got, "host 10.0.0.9 up") {
		t.Fatalf("tool result = %q", got)
	}
}

// A transcript over MaxCarryBytes is carried as the model last saw it — old
// large tool results elided — instead of being dropped.
func TestOversizedTranscriptIsCarriedElided(t *testing.T) {
	var prior []llm.Message
	for i := range 160 {
		id := fmt.Sprintf("c%d", i)
		prior = append(prior,
			llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Function: llm.FunctionCall{Name: "bash", Arguments: fmt.Sprintf(`{"command":"scan %d"}`, i)}}}},
			llm.Message{Role: "tool", ToolCallID: id, Name: "bash", Content: strings.Repeat("open port\n", 400)})
	}
	if wireBytes(prior) <= MaxCarryBytes {
		t.Fatal("test transcript is not oversized")
	}
	a := &Agent{System: "s"}
	a.LoadHistory(prior)
	a.toolResultsThisSend = 1
	got := a.Transcript()
	if got == nil {
		t.Fatal("an oversized transcript that elides under the cap was dropped")
	}
	if wireBytes(got) > MaxCarryBytes || !strings.HasPrefix(got[1].Content, stubPrefix) || got[len(got)-1].Content != prior[len(prior)-1].Content {
		t.Fatalf("carry = %d bytes, first result %.60q", wireBytes(got), got[1].Content)
	}
}

// A request about to pass 80% of the model's window is compacted first,
// instead of waiting for the provider to reject it.
func TestProactiveCompaction(t *testing.T) {
	llm.SetContextLength("small/model", 20000)
	big := strings.Repeat("port 22 open\n", 400)
	var summarized int
	d := &optsDoer{fn: func(call int) *llm.Response {
		return nil
	}}
	d.fn = func(call int) *llm.Response {
		last := d.got[call]
		if last[0].Content == SummarizeSystemPrompt {
			summarized++
			return &llm.Response{Message: llm.Message{Role: "assistant", Content: "SUMMARY"}}
		}
		if call >= 12 {
			return &llm.Response{Message: llm.Message{Role: "assistant", Content: "done"}, Usage: llm.Usage{PromptTokens: 2000}}
		}
		// The prompt grows ~1.7K tokens a step: crosses 80% of 20K by step ~8.
		prompt := 2000 + 1700*call
		return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: fmt.Sprintf("c%d", call), Type: "function",
			Function: llm.FunctionCall{Name: "scan", Arguments: fmt.Sprintf(`{"n":%d}`, call)}}}}, Usage: llm.Usage{PromptTokens: prompt}}
	}
	reg := NewRegistry()
	reg.Register(Tool{Def: schema("scan", "s", obj(props{})), Handler: func(context.Context, map[string]any) (string, error) { return big, nil }})
	a := &Agent{Client: d, Model: "small/model", Registry: reg, MaxSteps: 30}
	res, err := a.Run(context.Background(), "scan everything")
	if err != nil {
		t.Fatal(err)
	}
	if summarized == 0 {
		t.Fatal("no proactive compaction before the window filled")
	}
	if summarized > 4 {
		t.Fatalf("compacted %d times: thrashing", summarized)
	}
	if res.Answer != "done" {
		t.Fatalf("answer = %q", res.Answer)
	}
}
