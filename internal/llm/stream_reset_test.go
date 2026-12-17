package llm

import (
	"strings"
	"testing"
)

func TestStreamSparseChoices(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_REASONING_REPLAY", "")
	const stream = `data: {"provider":"p","choices":[{"delta":{"content":"one","reasoning":"think","tool_calls":[{"index":0,"id":"first","function":{"name":"lookup","arguments":"{}"}}]}},{"delta":{"content":"ignored"}}]}
data: {"usage":{"total_tokens":44}}
data: {"choices":[{}]}
data: {"choices":[{"delta":{"content":"two"}}]}
data: {"choices":[{"finish_reason":"stop"}]}
data: [DONE]
`
	var text string
	r, _, err := new(Client).readStream(strings.NewReader(stream), nil, ChatOptions{}, func(s string) { text += s }, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := r.Message
	if text != "onetwo" || m.Content != text || m.Reasoning != "think" || len(m.ToolCalls) != 1 || m.ToolCalls[0].Function.Arguments != "{}" || r.FinishReason != "stop" || r.Usage.TotalTokens != 44 || r.Provider != "p" {
		t.Fatalf("fields carried between events: text=%q response=%+v", text, r)
	}
}

func BenchmarkStreamTextFragments(b *testing.B) {
	stream := strings.Repeat("data: {\"choices\":[{\"delta\":{\"content\":\"word\"}}]}\n\n", 4096) + "data: [DONE]\n"
	c := new(Client)
	b.ReportAllocs()
	for b.Loop() {
		r, _, err := c.readStream(strings.NewReader(stream), nil, ChatOptions{}, nil, nil)
		if err != nil || len(r.Message.Content) != 16384 {
			b.Fatal("incomplete stream", err)
		}
	}
}
