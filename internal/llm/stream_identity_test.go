package llm

import (
	"strings"
	"testing"
)

// Different identities at one index can splice the first call's arguments
// into the second call, even when the assembled JSON looks complete.
func TestStreamToolIdentity(t *testing.T) {
	const first = `data: {"choices":[{"delta":{"content":"partial","tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"x\"}"}}]}}]}
`
	for _, tc := range []struct {
		name, delta string
		valid       bool
	}{
		{"conflicting id", `{"index":0,"id":"b"}`, false},
		{"conflicting name", `{"index":0,"function":{"name":"write_file"}}`, false},
		{"conflicting type", `{"index":0,"type":"custom"}`, false},
		{"negative index", `{"index":-1,"id":"b"}`, false},
		{"same metadata", `{"index":0,"id":"a","type":"function","function":{"name":"read_file"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := first + `data: {"choices":[{"delta":{"tool_calls":[` + tc.delta + `]}}]}
data: [DONE]
`
			r, emitted, err := new(Client).readStream(strings.NewReader(s), nil, ChatOptions{}, func(string) {}, nil)
			if !emitted || r == nil || r.Message.Content != "partial" {
				t.Fatalf("lost visible content: %+v, %v", r, err)
			}
			if tc.valid {
				if err != nil || len(r.Message.ToolCalls) != 1 || r.Message.ToolCalls[0].Function.Arguments != `{"path":"x"}` {
					t.Fatalf("valid repeat: %+v, %v", r, err)
				}
			} else if ae, ok := err.(*APIError); !ok || !ae.Retryable() || len(r.Message.ToolCalls) != 0 {
				t.Fatalf("accepted conflicting tool metadata: %+v, %v", r, err)
			}
		})
	}
}
