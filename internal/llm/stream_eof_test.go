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

// A complete-looking write can be just the first member of a truncated batch.
// A normal HTTP EOF leaves Scanner.Err nil even when the generation is unfinished.
func TestStreamEOFRetriesBeforeToolDispatch(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if hits.Add(1) == 1 {
			io.WriteString(w, `data: {"provider":"Interrupted","choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"write_file","arguments":"{\"path\":\"x\",\"content\":\"test\"}"}}]}}]}`+"\n\n")
			return
		}
		io.WriteString(w, okStream)
	}))
	defer srv.Close()
	c := New("test", WithBaseURL(srv.URL))
	var seen string
	r, err := c.ChatStream(context.Background(), nil, ChatOptions{Model: "m"}, func(s string) { seen += s })
	if err != nil || hits.Load() != 2 || seen != "hi" || r == nil || r.Message.Content != "hi" || len(r.Message.ToolCalls) != 0 {
		t.Fatalf("calls=%d seen=%q resp=%+v err=%v", hits.Load(), seen, r, err)
	}
}

func TestStreamEOFKeepsVisiblePartialWithoutRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"partial"}}]}`+"\n\n")
	}))
	defer srv.Close()
	c := New("test", WithBaseURL(srv.URL))
	var seen string
	r, err := c.ChatStream(context.Background(), nil, ChatOptions{Model: "m"}, func(s string) { seen += s })
	if err == nil || hits.Load() != 1 || seen != "partial" || r == nil || r.Message.Content != seen {
		t.Fatalf("calls=%d seen=%q resp=%+v err=%v", hits.Load(), seen, r, err)
	}
}

func TestStreamEOFAcceptsTerminalMarkers(t *testing.T) {
	for _, end := range []string{"[DONE]", `{"choices":[{"finish_reason":"stop"}]}`, `{"choices":[{"native_finish_reason":"stop"}]}`} {
		s := `data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\ndata: " + end + "\n\n"
		r, _, err := new(Client).readStream(strings.NewReader(s), nil, ChatOptions{}, nil, nil)
		if err != nil || r == nil || r.Message.Content != "ok" {
			t.Errorf("terminal marker %s: resp=%+v err=%v", end, r, err)
		}
	}
}
