package llm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCorruptStream(t *testing.T) {
	for _, visible := range []bool{false, true} {
		first := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"1","function":{"name":"write_file","arguments":"{\"path\":\"x\",\"content\":\""}}]}}]}`
		name := "retry unseen tool batch"
		if visible {
			name = "retain visible text without replay"
			first = `data: {"choices":[{"delta":{"content":"partial"}}]}`
		}
		t.Run(name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if hits.Add(1) > 1 {
					io.WriteString(w, ": keepalive\n\ndata: \n\n"+okStream)
					return
				}
				// Skipping the broken middle event would produce a valid empty write.
				io.WriteString(w, first+"\n\n"+`data: {"choices":[{"delta":"private-fragment"

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"}"}}]},"finish_reason":"tool_calls"}]}

data: [DONE]

`)
			}))
			defer srv.Close()
			c := New("test", WithBaseURL(srv.URL))
			var seen string
			r, err := c.ChatStream(context.Background(), nil, ChatOptions{Model: "m"}, func(s string) { seen += s })
			if visible {
				if err == nil || strings.Contains(err.Error(), "private-fragment") || hits.Load() != 1 || seen != "partial" || r == nil || r.Message.Content != seen {
					t.Fatalf("hits=%d seen=%q response=%+v err=%v", hits.Load(), seen, r, err)
				}
			} else if err != nil || hits.Load() != 2 || seen != "hi" || r == nil || len(r.Message.ToolCalls) != 0 {
				t.Fatalf("hits=%d seen=%q response=%+v err=%v", hits.Load(), seen, r, err)
			}
		})
	}
}
