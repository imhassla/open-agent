package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// The loop seen live deep in a long Kali task: two lines alternating until
// the output limit.
const seenLoop = "Let me do it. I'll read the file (whole) and run bash to list msg types in kk2.pcap.\n\n" +
	"Let me go. Let me read the file. I'll read 1–380. And bash inspect.\n\n"

func TestLoopDetectorCatchesLoops(t *testing.T) {
	for name, text := range map[string]string{
		"alternating lines":  "I looked at the capture first.\n\n" + strings.Repeat(seenLoop, 7),
		"one sentence":       strings.Repeat("Wait, I need to check the config again. ", 12),
		"short sentence":     strings.Repeat("Let me go. ", 40),
		"repeated paragraph": strings.Repeat("First I read the parser. Then I fix the offset bug. Then I run the tests. Finally I report.\n", 6),
		"cyrillic":           strings.Repeat("Сейчас прочитаю файл и запущу тесты.\n", 10),
	} {
		if !Looping(text) {
			t.Errorf("%s: not detected", name)
		}
	}
}

func TestLoopDetectorLeavesNormalTextAlone(t *testing.T) {
	var list strings.Builder
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&list, "%d. Step %d: read section %d of the report.\n", i, i, i)
	}
	log := "```\n" + strings.Repeat("connect to 10.0.0.5 port 22: Connection refused\n", 50) + "```\n"
	for name, text := range map[string]string{
		"numbered list": list.String(),
		"quoted log":    "The scan output:\n" + log + "So the port is closed.",
		"table":         "| a | b |\n|---|---|\n" + strings.Repeat("| 0 | 0 |\n", 30),
		"matrix":        strings.Repeat("0, 0, 0, 0, 0, 0, 0, 0,\n", 40),
		"five repeats":  strings.Repeat("I will now read the parser and the tests again.\n", 5),
		"prose": "I read the parser. The offset bug is in decode(). I fixed it and ran the tests. " +
			"All 14 pass. I also checked the CLI. It prints the same output as before. Done.",
	} {
		if Looping(text) {
			t.Errorf("%s: flagged as a loop", name)
		}
	}
}

// A streamed reply stuck in a loop is abandoned early, reported as
// FinishRepetition, and nothing after the cut reaches the screen.
func TestStreamAbandonsALoop(t *testing.T) {
	var sent atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for i := 0; i < 400; i++ {
			for _, line := range strings.SplitAfter(seenLoop, "\n") {
				if line == "" {
					continue
				}
				b, _ := jsonString(line)
				if _, err := fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", b); err != nil {
					return
				}
				sent.Add(1)
				fl.Flush()
			}
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":8000}}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	var shown strings.Builder
	c := New("k", WithBaseURL(srv.URL))
	resp, err := c.ChatStream(context.Background(), nil, ChatOptions{Model: "m"}, func(s string) { shown.WriteString(s) })
	if err != nil {
		t.Fatal(err)
	}
	if resp.FinishReason != FinishRepetition {
		t.Fatalf("finish = %q, want %q", resp.FinishReason, FinishRepetition)
	}
	if n := strings.Count(shown.String(), "Let me go."); n > 10 {
		t.Fatalf("the loop was shown %d times before the cut", n)
	}
	if resp.Usage != (Usage{}) {
		t.Fatalf("usage = %+v, want none (the stream was abandoned)", resp.Usage)
	}
}

// A loop in the thinking is cut off too, though none of it is shown.
func TestStreamAbandonsAThinkingLoop(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i < 300; i++ {
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning\":\"Wait, maybe the header is big-endian. Let me re-check.\\n\"}}]}\n\n")
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	resp, err := New("k", WithBaseURL(srv.URL)).ChatStream(context.Background(), nil, ChatOptions{Model: "m"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.FinishReason != FinishRepetition {
		t.Fatalf("finish = %q, want %q", resp.FinishReason, FinishRepetition)
	}
}

// A non-streamed reply is checked after the fact: billed, but marked.
func TestChatMarksALoop(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		b, _ := jsonString(strings.Repeat(seenLoop, 20))
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%s},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":8000,"total_tokens":8010}}`, b)
	}))
	defer srv.Close()
	resp, err := New("k", WithBaseURL(srv.URL)).Chat(context.Background(), nil, ChatOptions{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.FinishReason != FinishRepetition || resp.Message.Content != "" || resp.Usage.CompletionTokens != 8000 {
		t.Fatalf("resp = %+v, want an empty FinishRepetition reply that keeps its usage", resp)
	}
}

func jsonString(s string) (string, error) {
	b, err := json.Marshal(s)
	return string(b), err
}
