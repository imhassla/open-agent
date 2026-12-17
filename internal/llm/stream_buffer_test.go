package llm

import (
	"strings"
	"testing"
)

func TestStreamBufferReuse(t *testing.T) {
	// Force multiple scanner refills while retaining the first event's fields.
	stream := `: keep-alive
data:
data:   {"provider":"first","choices":[{"delta":{"content":"α","tool_calls":[{"index":0,"id":"one","function":{"name":"lookup","arguments":"{"}}]}}]}

` + strings.Repeat("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\r\n\r\n", 4096) + `data:{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]}}]}
data:  [DONE]  `
	r, _, err := new(Client).readStream(strings.NewReader(stream), nil, ChatOptions{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	calls := r.Message.ToolCalls
	if r.Provider != "first" || r.Message.Content != "α"+strings.Repeat("x", 4096) || len(calls) != 1 || calls[0].ID != "one" || calls[0].Function.Name != "lookup" || calls[0].Function.Arguments != "{}" {
		t.Fatalf("stream fields changed across reads: provider=%q content length=%d calls=%+v", r.Provider, len(r.Message.Content), calls)
	}
}
