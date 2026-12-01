package tools

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMCP is an in-process NDJSON MCP server over io.Pipe. handle gets each
// client message (request or notification) and returns a raw reply line ("" =
// none). Everything the client sent is recorded in got.
type fakeMCP struct {
	mu  sync.Mutex
	got []map[string]any
	out io.Writer
}

func (f *fakeMCP) sent() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.got...)
}

func (f *fakeMCP) push(line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	io.WriteString(f.out, line+"\n")
}

func newFakeMCP(t *testing.T, handle func(f *fakeMCP, m map[string]any) string) (*MCPClient, *fakeMCP) {
	t.Helper()
	cr, cw := io.Pipe() // client -> server
	sr, sw := io.Pipe() // server -> client
	f := &fakeMCP{out: sw}
	rc := &rpcConn{stdin: cw, stdout: sr, ndjson: true, pending: map[int]chan json.RawMessage{}, closed: make(chan struct{})}
	rc.serve()
	go func() {
		sc := bufio.NewScanner(cr)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue
			}
			f.mu.Lock()
			f.got = append(f.got, m)
			f.mu.Unlock()
			if reply := handle(f, m); reply != "" {
				f.push(reply)
			}
		}
	}()
	t.Cleanup(func() { cw.Close(); sw.Close() })
	return &MCPClient{Name: "fake", rpc: rc}, f
}

func idOf(m map[string]any) int { n, _ := m["id"].(float64); return int(n) }

func reply(m map[string]any, result string) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m["id"], "result": json.RawMessage(result)})
	return string(b)
}

func replyErr(m map[string]any, code int, msg string) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m["id"], "error": map[string]any{"code": code, "message": msg}})
	return string(b)
}

func versionOf(m map[string]any) string {
	p, _ := m["params"].(map[string]any)
	v, _ := p["protocolVersion"].(string)
	return v
}

func methods(f *fakeMCP) []string {
	var out []string
	for _, m := range f.sent() {
		s, _ := m["method"].(string)
		out = append(out, s)
	}
	return out
}

func TestHandshakeOffers2025AndAcceptsServerVersion(t *testing.T) {
	c, f := newFakeMCP(t, func(f *fakeMCP, m map[string]any) string {
		if m["method"] == "initialize" {
			return reply(m, `{"protocolVersion":"2024-11-05","capabilities":{}}`) // older: server picks
		}
		return ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.handshake(ctx); err != nil {
		t.Fatal(err)
	}
	if got := versionOf(f.sent()[0]); got != "2025-06-18" {
		t.Errorf("offered %q", got)
	}
	if c.protocolVersion != "2024-11-05" {
		t.Errorf("negotiated version = %q", c.protocolVersion)
	}
	time.Sleep(50 * time.Millisecond)
	if ms := methods(f); len(ms) != 2 || ms[1] != "notifications/initialized" {
		t.Errorf("methods = %v", ms)
	}
}

func TestHandshakeErrorFallsBackToLegacyVersion(t *testing.T) {
	c, f := newFakeMCP(t, func(f *fakeMCP, m map[string]any) string {
		if m["method"] != "initialize" {
			return ""
		}
		if versionOf(m) != "2024-11-05" {
			return replyErr(m, -32602, "unsupported protocol version")
		}
		return reply(m, `{"protocolVersion":"2024-11-05"}`)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.handshake(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(f.sent()); n < 2 || versionOf(f.sent()[1]) != "2024-11-05" {
		t.Errorf("no legacy retry: %v", f.sent())
	}
}

func TestHandshakeDiscoverFallback(t *testing.T) {
	c, f := newFakeMCP(t, func(f *fakeMCP, m map[string]any) string {
		switch m["method"] {
		case "initialize":
			return replyErr(m, -32601, "method not found")
		case "server/discover":
			// 2026-07-28 style: resultType + unknown fields must be tolerated.
			return reply(m, `{"resultType":"complete","supportedVersions":["2026-07-28"]}`)
		case "tools/list":
			return reply(m, `{"resultType":"complete","tools":[{"name":"echo"}]}`)
		}
		return ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.handshake(ctx); err != nil {
		t.Fatal(err)
	}
	ts, err := c.listTools(ctx)
	if err != nil || len(ts) != 1 || ts[0].Name != "echo" {
		t.Fatalf("tools = %v, %v", ts, err)
	}
	if ms := methods(f); ms[0] != "initialize" || ms[1] != "server/discover" {
		t.Errorf("methods = %v", ms)
	}
}

func TestHandshakeBothFail(t *testing.T) {
	c, _ := newFakeMCP(t, func(f *fakeMCP, m map[string]any) string { return replyErr(m, -32601, "nope") })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.handshake(ctx); err == nil {
		t.Fatal("expected error")
	}
}

func TestServerRequestsAnswered(t *testing.T) {
	c, f := newFakeMCP(t, func(f *fakeMCP, m map[string]any) string { return "" })
	_ = c
	f.push(`{"jsonrpc":"2.0","id":"p1","method":"ping"}`)
	f.push(`{"jsonrpc":"2.0","id":7,"method":"sampling/createMessage","params":{}}`)
	deadline := time.Now().Add(3 * time.Second)
	var ping, other map[string]any
	for time.Now().Before(deadline) && (ping == nil || other == nil) {
		for _, m := range f.sent() {
			if m["id"] == "p1" {
				ping = m
			}
			if idOf(m) == 7 {
				other = m
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ping == nil || other == nil {
		t.Fatalf("missing replies: %v", f.sent())
	}
	if r, ok := ping["result"].(map[string]any); !ok || len(r) != 0 {
		t.Errorf("ping reply = %v", ping)
	}
	e, _ := other["error"].(map[string]any)
	if e == nil || e["code"] != float64(-32601) || other["result"] != nil {
		t.Errorf("unsupported reply = %v", other)
	}
}

func TestCallCancelledSendsNotification(t *testing.T) {
	c, f := newFakeMCP(t, func(f *fakeMCP, m map[string]any) string { return "" }) // never answers
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.CallTool(ctx, "slow", nil); err == nil {
		t.Fatal("expected timeout")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, m := range f.sent() {
			if m["method"] == "notifications/cancelled" {
				p := m["params"].(map[string]any)
				if p["requestId"] != float64(0) || !strings.Contains(p["reason"].(string), "deadline") {
					t.Errorf("params = %v", p)
				}
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no notifications/cancelled sent")
}

func TestRenderMCPResultMedia(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	png := []byte("\x89PNG\r\n\x1a\nfake")
	b64 := base64.StdEncoding.EncodeToString(png)
	res := `{"resultType":"complete","content":[
		{"type":"text","text":"rendered"},
		{"type":"image","data":"` + b64 + `","mimeType":"image/png"},
		{"type":"resource","resource":{"uri":"file:///a.txt","mimeType":"text/plain","text":"embedded body"}},
		{"type":"resource","resource":{"uri":"file:///a.pdf","mimeType":"application/pdf","blob":"` + b64 + `"}},
		{"type":"resource_link","uri":"file:///x","name":"X"}]}`
	out, err := renderMCPResult("pdf craft", "render_preview", json.RawMessage(res))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"rendered",
		"[image saved: .open-agent/mcp-media/pdf_craft-render_preview-1.png, image/png, 12 bytes]",
		"embedded body",
		"[resource saved: .open-agent/mcp-media/pdf_craft-render_preview-1.pdf, application/pdf, 12 bytes]",
		"[resource: X file:///x]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	got, err := os.ReadFile(".open-agent/mcp-media/pdf_craft-render_preview-1.png")
	if err != nil || string(got) != string(png) {
		t.Errorf("saved file wrong: %q %v", got, err)
	}
	// A second call must not overwrite the first.
	out2, _ := renderMCPResult("pdf craft", "render_preview", json.RawMessage(res))
	if !strings.Contains(out2, "render_preview-2.png") {
		t.Errorf("expected fresh index, got:\n%s", out2)
	}
}

func TestRenderMCPResultMediaConfinedAndBad(t *testing.T) {
	t.Chdir(t.TempDir())
	out, err := renderMCPResult("s", "t", json.RawMessage(`{"content":[{"type":"image","data":"!!!notb64","mimeType":"image/png"}]}`))
	if err != nil || !strings.Contains(out, "invalid base64") {
		t.Errorf("out=%q err=%v", out, err)
	}
	// Hostile server/tool names are sanitized into a single path component.
	b64 := base64.StdEncoding.EncodeToString([]byte("x"))
	out, _ = renderMCPResult("../..", "../../etc/passwd", json.RawMessage(`{"content":[{"type":"image","data":"`+b64+`","mimeType":"image/png"}]}`))
	if !strings.Contains(out, "saved: .open-agent/mcp-media/") || strings.Contains(out, "..") {
		t.Errorf("unsanitized: %s", out)
	}
}

func TestRenderMCPResultStructured(t *testing.T) {
	out, err := renderMCPResult("s", "t", json.RawMessage(`{"resultType":"complete","content":[],"structuredContent":{"a": 1, "b": [true]}}`))
	if err != nil || out != `{"a":1,"b":[true]}` {
		t.Errorf("out=%q err=%v", out, err)
	}
	// Text present → structuredContent not duplicated.
	out, _ = renderMCPResult("s", "t", json.RawMessage(`{"content":[{"type":"text","text":"hi"}],"structuredContent":{"a":1}}`))
	if out != "hi" {
		t.Errorf("out=%q", out)
	}
	// Large structured content is capped.
	big := `{"structuredContent":{"k":"` + strings.Repeat("x", 200<<10) + `"}}`
	out, _ = renderMCPResult("s", "t", json.RawMessage(big))
	if len(out) > 70<<10 || !strings.Contains(out, "capped") {
		t.Errorf("not capped: %d bytes", len(out))
	}
	// isError with structured content surfaces as error.
	if _, err := renderMCPResult("s", "t", json.RawMessage(`{"isError":true,"structuredContent":{"code":5}}`)); err == nil || !strings.Contains(err.Error(), `{"code":5}`) {
		t.Errorf("err = %v", err)
	}
}
