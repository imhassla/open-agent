package agent

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

// init lowers the context gate so the pre-existing tests keep exercising the
// elision logic on their small transcripts.
func init() { elideMinContext = 0 }

// bigResult builds a tool result string of exactly n bytes.
func bigResult(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("x", n)
}

// stubFor mirrors the exact stub format elideOldToolResults produces.
func stubFor(name string, n int) string {
	return fmt.Sprintf("[earlier %s output elided, %d bytes — re-run the tool if you need it]", name, n)
}

func TestElideFewerThanThresholdUnchanged(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	var msgs []llm.Message
	msgs = append(msgs, llm.Message{Role: "system", Content: bigResult(5000)})
	// elideKeepTurns+elideChunk-1 assistant turns -> untouched.
	for i := 0; i < elideKeepTurns+elideChunk-1; i++ {
		msgs = append(msgs, llm.Message{Role: "assistant", Content: "thinking"})
		msgs = append(msgs, llm.Message{Role: "tool", Name: "grep", ToolCallID: fmt.Sprintf("c%d", i), Content: bigResult(5000)})
	}

	got := elideOldToolResults(msgs)
	if len(got) != len(msgs) {
		t.Fatalf("length changed: got %d want %d", len(got), len(msgs))
	}
	// same slice (no copy made).
	if &got[0] != &msgs[0] {
		t.Fatalf("expected the original slice to be returned unchanged")
	}
	for i := range msgs {
		if !reflect.DeepEqual(got[i], msgs[i]) {
			t.Fatalf("message %d changed", i)
		}
	}
}

// buildTranscript builds A assistant turns, each followed by a tool result of
// the given byte size, and returns the transcript plus the indices of the tool
// messages in order.
func buildTranscript(assistants int, toolBytes int) ([]llm.Message, []int) {
	msgs := []llm.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "hello"},
	}
	var toolIdx []int
	for i := 0; i < assistants; i++ {
		msgs = append(msgs, llm.Message{Role: "assistant", Content: "thinking"})
		toolIdx = append(toolIdx, len(msgs))
		msgs = append(msgs, llm.Message{
			Role:       "tool",
			Name:       "grep",
			ToolCallID: fmt.Sprintf("call-%d", i),
			Content:    bigResult(toolBytes),
		})
	}
	return msgs, toolIdx
}

func TestElideLongTranscript(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	const assistants = 12
	msgs, toolIdx := buildTranscript(assistants, 5000)

	// Add special cases at known positions.
	// small old result: replace tool 0's content with 100 bytes.
	msgs[toolIdx[0]].Content = bigResult(100)
	// todo_write old result: tool 1.
	msgs[toolIdx[1]].Name = "todo_write"
	// final_answer old result: tool 2.
	msgs[toolIdx[2]].Name = "final_answer"

	// cutTurns = ((12-4)/4)*4 = 8 -> tools at turns 0..7 eligible (indices 0..7),
	// newest 4 turns (8..11) kept intact.
	got := elideOldToolResults(msgs)
	if len(got) != len(msgs) {
		t.Fatalf("length changed: %d vs %d", len(got), len(msgs))
	}

	for i, idx := range toolIdx {
		want := msgs[idx].Content
		switch {
		case i < 8 && msgs[idx].Name != "todo_write" && msgs[idx].Name != "final_answer" && len(msgs[idx].Content) > elideMinBytes:
			want = stubFor(msgs[idx].Name, len(msgs[idx].Content))
		}
		if got[idx].Content != want {
			t.Fatalf("tool %d (idx %d): got %q want %q", i, idx, got[idx].Content, want)
		}
	}

	// Explicit expectations for the special cases.
	if got[toolIdx[0]].Content != bigResult(100) {
		t.Fatalf("small old result should stay intact, got %q", got[toolIdx[0]].Content)
	}
	if got[toolIdx[1]].Content != bigResult(5000) {
		t.Fatalf("todo_write old result should stay intact")
	}
	if got[toolIdx[2]].Content != bigResult(5000) {
		t.Fatalf("final_answer old result should stay intact")
	}
	// Newest 4 turns intact.
	for i := 8; i < assistants; i++ {
		if got[toolIdx[i]].Content != bigResult(5000) {
			t.Fatalf("newest result %d should stay intact", i)
		}
	}
}

func TestElideDoesNotMutateInput(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	msgs, toolIdx := buildTranscript(12, 5000)
	before := make([]llm.Message, len(msgs))
	copy(before, msgs)

	got := elideOldToolResults(msgs)

	for i := range msgs {
		if !reflect.DeepEqual(msgs[i], before[i]) {
			t.Fatalf("input message %d was mutated", i)
		}
	}
	// The replaced elements in the returned slice must be different from the
	// input's backing array (we copied, not aliased).
	if &got[0] == &msgs[0] {
		t.Fatalf("expected a new slice when replacements happened")
	}
	if got[toolIdx[0]].Content == msgs[toolIdx[0]].Content {
		t.Fatalf("expected first old tool result to be elided")
	}
}

func TestElidePreservesPairing(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	msgs, _ := buildTranscript(12, 5000)
	got := elideOldToolResults(msgs)

	if len(got) != len(msgs) {
		t.Fatalf("count changed: %d vs %d", len(got), len(msgs))
	}
	for i := range msgs {
		if got[i].Role != msgs[i].Role {
			t.Fatalf("role order changed at %d", i)
		}
		if got[i].ToolCallID != msgs[i].ToolCallID {
			t.Fatalf("ToolCallID changed at %d", i)
		}
		if got[i].Name != msgs[i].Name {
			t.Fatalf("Name changed at %d", i)
		}
	}
}

func TestElideMonotonicAndStable(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	// Grow the transcript one assistant turn at a time, A = 8..20.
	var prevElided map[int]string
	var prevCutGroup int = -1
	for a := 8; a <= 20; a++ {
		msgs, toolIdx := buildTranscript(a, 5000)
		got := elideOldToolResults(msgs)

		elided := map[int]string{}
		for i, idx := range toolIdx {
			if got[idx].Content != msgs[idx].Content {
				elided[i] = got[idx].Content
			}
		}

		cutTurns := ((a - elideKeepTurns) / elideChunk) * elideChunk
		// Elided set must be exactly turns [0, cutTurns).
		if len(elided) != cutTurns {
			t.Fatalf("A=%d: elided %d results, want %d", a, len(elided), cutTurns)
		}
		for i := 0; i < cutTurns; i++ {
			if _, ok := elided[i]; !ok {
				t.Fatalf("A=%d: turn %d should be elided", a, i)
			}
		}

		// Stability: anything elided at A-1 must be byte-identical at A.
		for i, want := range prevElided {
			if have, ok := elided[i]; !ok || have != want {
				t.Fatalf("A=%d: previously elided turn %d changed (have=%q want=%q ok=%v)", a, i, have, want, ok)
			}
		}

		// The set of elided indices only changes when the chunk group changes.
		group := cutTurns / elideChunk
		if prevCutGroup >= 0 && group == prevCutGroup && len(elided) != len(prevElided) {
			t.Fatalf("A=%d: elided set changed within the same chunk group", a)
		}
		prevCutGroup = group
		prevElided = elided
	}
}

func TestElideNeverTouchesNonToolMessages(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	msgs := []llm.Message{
		{Role: "system", Content: bigResult(9000)},
		{Role: "user", Content: bigResult(9000)},
	}
	for i := 0; i < 12; i++ {
		msgs = append(msgs, llm.Message{Role: "assistant", Content: bigResult(9000)})
		msgs = append(msgs, llm.Message{Role: "tool", Name: "grep", ToolCallID: fmt.Sprintf("c%d", i), Content: bigResult(5000)})
	}

	got := elideOldToolResults(msgs)
	if got[0].Content != bigResult(9000) {
		t.Fatalf("system message was touched")
	}
	if got[1].Content != bigResult(9000) {
		t.Fatalf("user message was touched")
	}
	for i := 2; i < len(msgs); i += 2 {
		if got[i].Content != bigResult(9000) {
			t.Fatalf("assistant message at %d was touched", i)
		}
	}
}

func TestElideGate(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	old := elideMinContext
	t.Cleanup(func() { elideMinContext = old })
	elideMinContext = 100 * 1024

	// ~60KB: below the gate, nothing is elided and the input slice is returned.
	small, _ := buildTranscript(12, 5000)
	got := elideOldToolResults(small)
	if &got[0] != &small[0] {
		t.Fatalf("below the gate the original slice must be returned unchanged")
	}

	// ~150KB: above the gate, the oldest tool result is elided.
	big, toolIdx := buildTranscript(30, 5000)
	gotBig := elideOldToolResults(big)
	if !strings.HasPrefix(gotBig[toolIdx[0]].Content, stubPrefix) {
		t.Fatalf("above the gate the oldest tool result should be elided, got %q", gotBig[toolIdx[0]].Content)
	}
}

func TestElideConsecutiveRequestsSharePrefix(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	old := elideMinContext
	t.Cleanup(func() { elideMinContext = old })
	elideMinContext = 100 * 1024

	const maxA = 60
	req := make([][]llm.Message, maxA+1)
	stubs := make([]int, maxA+1)
	for a := 1; a <= maxA; a++ {
		msgs, _ := buildTranscript(a, 5000)
		req[a] = elideOldToolResults(msgs)
		for _, m := range req[a] {
			if strings.HasPrefix(m.Content, stubPrefix) {
				stubs[a]++
			}
		}
	}

	boundaries := 0
	for a := 1; a < maxA; a++ {
		if stubs[a+1] < stubs[a] {
			t.Fatalf("stub count decreased from a=%d (%d) to a=%d (%d)", a, stubs[a], a+1, stubs[a+1])
		}
		if stubs[a] != stubs[a+1] {
			boundaries++
			continue
		}
		// Same stub count: the request must be a byte-stable prefix of the next.
		if len(req[a]) > len(req[a+1]) {
			t.Fatalf("a=%d: request longer than the next one", a)
		}
		if !reflect.DeepEqual(req[a], req[a+1][:len(req[a])]) {
			t.Fatalf("a=%d: request is not a stable prefix of a=%d", a, a+1)
		}
	}

	if boundaries < 1 {
		t.Fatalf("expected at least one boundary event, got %d", boundaries)
	}
	if max := maxA/elideChunk + 2; boundaries > max {
		t.Fatalf("expected at most %d boundary events, got %d", max, boundaries)
	}
}

func TestElideKillSwitch(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "1")

	msgs, toolIdx := buildTranscript(20, 5000)
	got := elideOldToolResults(msgs)

	if len(got) != len(msgs) {
		t.Fatalf("length changed: got %d want %d", len(got), len(msgs))
	}
	if &got[0] != &msgs[0] {
		t.Fatalf("expected the identical original slice when the kill-switch is on")
	}
	for i := range msgs {
		if !reflect.DeepEqual(got[i], msgs[i]) {
			t.Fatalf("message %d changed with kill-switch on", i)
		}
	}
	for _, idx := range toolIdx {
		if strings.HasPrefix(got[idx].Content, stubPrefix) {
			t.Fatalf("tool result at %d was stubbed despite the kill-switch", idx)
		}
	}

	// Sanity check: without the env var the same transcript IS modified.
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	msgs2, toolIdx2 := buildTranscript(20, 5000)
	got2 := elideOldToolResults(msgs2)
	if &got2[0] == &msgs2[0] {
		t.Fatalf("expected a new slice when elision is enabled")
	}
	if got2[toolIdx2[0]].Content == msgs2[toolIdx2[0]].Content {
		t.Fatalf("expected the oldest tool result to be elided when enabled")
	}
}

func TestFlashToolResults(t *testing.T) {
	msgs, idx := buildTranscript(30, 7000)
	for _, tc := range []struct {
		model, override string
		stub            bool
	}{
		{llm.DeepSeekCoder, "", false},
		{llm.DeepSeekCoder, "0", true},
		{llm.DeepSeekCoder, "1", false},
		{"other", "", true},
		{"other", "1", false},
	} {
		t.Setenv("OPEN_AGENT_NO_ELIDE", tc.override)
		a := &Agent{Model: tc.model, msgs: msgs}
		got := a.requestMessages()[idx[0]].Content
		if strings.HasPrefix(got, stubPrefix) != tc.stub {
			t.Errorf("%+v: unexpected stubbing", tc)
		}
		if !tc.stub && got != msgs[idx[0]].Content {
			t.Errorf("%+v: result modified", tc)
		}
	}
}
