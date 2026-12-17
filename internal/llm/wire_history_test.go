package llm

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestWireHistoryJSON(t *testing.T) {
	for _, msgs := range [][]Message{nil, {}, {
		{Role: "user", Content: "a\n<&>Привет"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "abc", Type: "function", Function: FunctionCall{Name: "read_file", Arguments: `{"path":"test"}`}}}, ReasoningDetails: json.RawMessage(`[{"type":"reasoning.text","text":"ok"}]`)},
		{Role: "tool", ToolCallID: "abc", Name: "read_file", Content: "test"},
	}} {
		reference := make([]any, len(msgs))
		for i := range msgs {
			reference[i] = msgs[i]
		}
		want, err := json.Marshal(reference)
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(wireMessages(msgs))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("request changed: %s, want %s, error %v", got, want, err)
		}
	}
}

func BenchmarkWireHistoryJSON(b *testing.B) {
	msgs := make([]Message, 512)
	content := strings.Repeat("abcdefgh", 64)
	for i := range msgs {
		msgs[i] = Message{Role: "tool", Name: "read_file", Content: content, ToolCallID: "call"}
	}
	b.ReportAllocs()
	for b.Loop() {
		data, err := json.Marshal(wireMessages(msgs))
		if err != nil || len(data) < len(content)*len(msgs) {
			b.Fatal(err)
		}
	}
}
