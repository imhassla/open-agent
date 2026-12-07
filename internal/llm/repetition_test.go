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
		"alternating lines":  "I looked at the capture first.\n\n" + strings.Repeat(seenLoop, 9),
		"one sentence":       strings.Repeat("Wait, I need to check the config again. ", 12),
		"short sentence":     strings.Repeat("Let me go. ", 50),
		"repeated paragraph": strings.Repeat("First I read the parser. Then I fix the offset bug. Then I run the tests. Finally I report.\n", 8),
		"cyrillic":           strings.Repeat("Сейчас прочитаю файл и запущу тесты.\n", 12),
		"cjk full stops":     strings.Repeat("我现在读取文件并运行测试脚本检查输出。", 30),
		"long block":         strings.Repeat(longBlock(20), 9),
		"loop in open fence": "```bash\n" + strings.Repeat("cat /etc/passwd | grep root\n", 80),
		"after inline fence": "Run ```ls``` here.\n" + strings.Repeat(seenLoop, 9),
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
		"seven repeats": strings.Repeat("I will now read the parser and the tests again.\n", 7),
		"unfenced log":  "Build output:\n" + strings.Repeat("WARN deprecated: ioutil.ReadAll is deprecated\n", 6) + "Harmless.",
		"tilde fence":   "~~~\n" + strings.Repeat("WARN deprecated: ioutil.ReadAll is deprecated\n", 25) + "~~~\n",
		"loop then explanation": strings.Repeat(seenLoop, 9) + "\nThat was the model looping; the fix is below. " +
			"It cuts the stream. It drops the reply. It retries the step with a note and warmer sampling. " +
			"After two loops the turn stops. Each part has a test. The suite passes. The fix is ready.\n",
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
	resp, err := c.ChatStream(context.Background(), nil, ChatOptions{Model: "m", DetectLoops: true}, func(s string) { shown.WriteString(s) })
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
	resp, err := New("k", WithBaseURL(srv.URL)).ChatStream(context.Background(), nil, ChatOptions{Model: "m", DetectLoops: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.FinishReason != FinishRepetition {
		t.Fatalf("finish = %q, want %q", resp.FinishReason, FinishRepetition)
	}
	if len(resp.Message.Reasoning) < 300 {
		t.Fatalf("reasoning kept = %d bytes: the abandoned thinking cannot be billed", len(resp.Message.Reasoning))
	}
}

// A non-streamed reply is checked after the fact: billed, but marked.
func TestChatMarksALoop(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		b, _ := jsonString(strings.Repeat(seenLoop, 20))
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%s},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":8000,"total_tokens":8010}}`, b)
	}))
	defer srv.Close()
	resp, err := New("k", WithBaseURL(srv.URL)).Chat(context.Background(), nil, ChatOptions{Model: "m", DetectLoops: true})
	if err != nil {
		t.Fatal(err)
	}
	if resp.FinishReason != FinishRepetition || resp.Usage.CompletionTokens != 8000 {
		t.Fatalf("resp = %+v, want a FinishRepetition reply that keeps its usage", resp)
	}
}

func jsonString(s string) (string, error) {
	b, err := json.Marshal(s)
	return string(b), err
}

func longBlock(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "line %c of the block describes the next step\n", 'a'+i)
	}
	return b.String()
}

// Calls that do not ask for loop detection get the reply as it is.
func TestLoopDetectionIsOptIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		b, _ := jsonString(strings.Repeat(seenLoop, 20))
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%s},"finish_reason":"stop"}]}`, b)
	}))
	defer srv.Close()
	resp, err := New("k", WithBaseURL(srv.URL)).Chat(context.Background(), nil, ChatOptions{Model: "m"})
	if err != nil || resp.FinishReason == FinishRepetition {
		t.Fatalf("resp = %+v, %v: a call without DetectLoops was checked", resp, err)
	}
}

// Provider routing is OpenRouter's own unless OPEN_AGENT_PROVIDER_MODE asks:
// "pin" tries the last provider first (with fallbacks, never an ignored
// one), "price" sorts by price.
func TestProviderModes(t *testing.T) {
	prov := func(c *Client) map[string]any {
		b, _ := c.body(nil, ChatOptions{Model: "m", PreferProvider: "Crusoe"}, false)
		var m map[string]any
		json.Unmarshal(b, &m)
		p, _ := m["provider"].(map[string]any)
		return p
	}
	if p := prov(New("k")); p != nil {
		t.Fatalf("default routing changed: %v", p)
	}
	t.Setenv("OPEN_AGENT_PROVIDER_MODE", "pin")
	c := New("k")
	if p := prov(c); fmt.Sprint(p["order"]) != "[Crusoe]" || p["allow_fallbacks"] != true {
		t.Fatalf("pin: %v", p)
	}
	c.markBadProvider("Crusoe")
	if p := prov(c); p["order"] != nil {
		t.Fatalf("an ignored provider is still preferred: %v", p)
	}
	t.Setenv("OPEN_AGENT_PROVIDER_MODE", "price")
	if p := prov(New("k")); p["sort"] != "price" || p["order"] != nil {
		t.Fatalf("price: %v", p)
	}
}
