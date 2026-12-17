package llm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// Visible output makes the failure final. Keep the bill, never the tool batch.
func TestStreamProviderFailureAccounting(t *testing.T) {
	for _, tc := range []struct {
		name, frame string
		tokens      int
	}{
		{"top level", `{"error":{"code":502,"message":"upstream failed"},"usage":{"total_tokens":321,"cost":0.012}}`, 321},
		{"choice", `{"choices":[{"finish_reason":"error","error":{"code":502,"message":"failed"}}],"usage":{"total_tokens":321,"cost":0.012}}`, 321},
		{"no usage", `{"choices":[{"finish_reason":"error"}]}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, `data: {"provider":"test-provider","choices":[{"delta":{"content":"partial","tool_calls":[{"index":0,"id":"c","function":{"name":"write_file","arguments":"{}"}}]}}]}

data: `+tc.frame+"\n\ndata: [DONE]\n\n")
			}))
			defer srv.Close()
			c := New("test", WithBaseURL(srv.URL))
			var seen string
			r, err := c.ChatStream(context.Background(), nil, ChatOptions{Model: "m"}, func(s string) { seen += s })
			if err == nil || hits.Load() != 1 || seen != "partial" || r == nil || r.Message.Content != seen || len(r.Message.ToolCalls) != 0 || r.Provider != "test-provider" || r.Usage.EffectiveTotal() != tc.tokens || (tc.tokens > 0 && r.Usage.Cost != 0.012) {
				t.Fatalf("hits=%d seen=%q response=%+v err=%v", hits.Load(), seen, r, err)
			}
		})
	}
}
