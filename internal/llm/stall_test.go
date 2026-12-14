package llm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func shortStall(t *testing.T, first, idle time.Duration) {
	f, i := stallFirstData, stallIdle
	stallFirstData, stallIdle = first, idle
	t.Cleanup(func() { stallFirstData, stallIdle = f, i })
}

const okStream = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
	"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"

// A stream that sends only keepalive comments is cut and retried: before, the
// step waited the whole 300 s client timeout and then got the same upstream.
func TestStreamStallIsCutAndRetried(t *testing.T) {
	shortStall(t, 300*time.Millisecond, 300*time.Millisecond)
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		if atomic.AddInt64(&hits, 1) == 1 {
			for {
				io.WriteString(w, ": OPENROUTER PROCESSING\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		}
		io.WriteString(w, okStream)
	}))
	defer srv.Close()

	c := New("k", WithBaseURL(srv.URL))
	start := time.Now()
	resp, err := c.ChatStream(context.Background(), nil, ChatOptions{Model: "m"}, nil)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if resp.Message.Content != "hi" || atomic.LoadInt64(&hits) != 2 {
		t.Fatalf("content %q after %d attempts, want \"hi\" after 2", resp.Message.Content, hits)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("stall took %s to cut", d)
	}
}

// Data that keeps flowing is never cut, however long the stream runs.
func TestStreamWithSteadyDataIsNotCut(t *testing.T) {
	shortStall(t, 300*time.Millisecond, 300*time.Millisecond)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		for i := 0; i < 8; i++ {
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}
		io.WriteString(w, okStream)
	}))
	defer srv.Close()

	c := New("k", WithBaseURL(srv.URL))
	resp, err := c.ChatStream(context.Background(), nil, ChatOptions{Model: "m"}, nil)
	if err != nil || !strings.HasPrefix(resp.Message.Content, "xxxxxxxx") {
		t.Fatalf("resp %+v err %v", resp, err)
	}
}

// The stalled upstream is skipped on the retry.
func TestStalledProviderIsIgnored(t *testing.T) {
	c := New("k")
	c.markBadProvider("tenstorrent")
	if !ignoredTag(c.ignoredProviders(), "tenstorrent/fp8") {
		t.Fatal("stalled provider not ignored")
	}
}
