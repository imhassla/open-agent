package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseMCPTools(t *testing.T) {
	res := json.RawMessage(`{"tools":[
		{"name":"search","description":"web search","inputSchema":{"type":"object","properties":{"q":{"type":"string"}}}},
		{"name":"fetch","description":"get url"}]}`)
	ts, err := parseMCPTools(res)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 2 || ts[0].Name != "search" || ts[1].Name != "fetch" {
		t.Fatalf("parsed tools wrong: %+v", ts)
	}
	if ts[0].InputSchema["type"] != "object" {
		t.Errorf("inputSchema not preserved: %v", ts[0].InputSchema)
	}
}

func TestParseMCPToolResult(t *testing.T) {
	ok, err := parseMCPToolResult(json.RawMessage(`{"content":[{"type":"text","text":"hello"},{"type":"text","text":"world"}]}`))
	if err != nil || ok != "hello\nworld" {
		t.Fatalf("ok result = %q, err = %v", ok, err)
	}
	if _, err := parseMCPToolResult(json.RawMessage(`{"content":[{"type":"text","text":"boom"}],"isError":true}`)); err == nil {
		t.Error("isError result should be an error")
	}
	// Oversized results are capped head-biased with a marker so a reference dump
	// can't ride along in every later request.
	big := strings.Repeat("a", 100<<10) + "TAIL"
	raw, _ := json.Marshal(map[string]any{"content": []map[string]string{{"type": "text", "text": big}}})
	out, err := parseMCPToolResult(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > maxMCPBytes+200 || !strings.Contains(out, "bytes capped") || !strings.HasSuffix(out, "TAIL") || !strings.HasPrefix(out, "aaaa") {
		t.Fatalf("cap wrong: len=%d head=%q tail=%q", len(out), out[:8], out[len(out)-8:])
	}
	if small, _ := parseMCPToolResult(json.RawMessage(`{"content":[{"type":"text","text":"tiny"}]}`)); small != "tiny" {
		t.Fatalf("small output must pass through: %q", small)
	}
}

// Read-only tools (server annotation) are cached per args until a mutating call
// on the same server; a repeated large result comes back as a preview + pointer.
func TestMCPReadOnlyCache(t *testing.T) {
	c := NewMCPClientForTest("w", true, []MCPTool{
		{Name: "list", Annotations: map[string]any{"readOnlyHint": true}},
		{Name: "inspect", Annotations: map[string]any{"readOnlyHint": true}},
		{Name: "edit"},
	})
	calls := 0
	big := strings.Repeat("x", 10<<10)
	do := func(out string) func() (string, error) {
		return func() (string, error) { calls++; return out, nil }
	}
	if out, _ := c.cachedCall("list", map[string]any{"q": "a"}, do(big)); out != big {
		t.Fatal("first call must return the full result")
	}
	out, _ := c.cachedCall("list", map[string]any{"q": "a"}, do(big))
	if calls != 1 || len(out) >= len(big) || !strings.Contains(out, "identical to your earlier list call") {
		t.Fatalf("repeat should be served from cache as a preview: calls=%d out=%q", calls, out[:60])
	}
	if out, _ := c.cachedCall("list", map[string]any{"q": "b"}, do("small")); out != "small" || calls != 2 {
		t.Fatalf("different args must miss: %q calls=%d", out, calls)
	}
	if out, _ := c.cachedCall("list", map[string]any{"q": "b"}, do("small")); out != "small" || calls != 2 {
		t.Fatalf("small hit is repeated verbatim: %q calls=%d", out, calls)
	}
	// A mutating call invalidates everything.
	c.cachedCall("edit", map[string]any{}, do("ok"))
	if _, _ = c.cachedCall("list", map[string]any{"q": "a"}, do(big)); calls != 4 {
		t.Fatalf("cache must be dropped after a mutating call, calls=%d", calls)
	}
	// Errors are not cached.
	c.cachedCall("inspect", nil, func() (string, error) { calls++; return "", fmt.Errorf("boom") })
	if _, _ = c.cachedCall("inspect", nil, do("fine")); calls != 6 {
		t.Fatalf("error must not be cached, calls=%d", calls)
	}
}

func TestMCPReadCacheInvalidationOnMutation(t *testing.T) {
	c := NewMCPClientForTest("w", false, []MCPTool{
		{Name: "read", Annotations: map[string]any{"readOnlyHint": true}},
		{Name: "edit"},
	})
	calls := 0
	read := func() (string, error) { calls++; return fmt.Sprint(calls), nil }
	c.cachedCall("read", nil, read)
	if _, err := c.cachedCall("edit", nil, func() (string, error) {
		return "", fmt.Errorf("mutated, then failed")
	}); err == nil {
		t.Fatal("expected mutating call error")
	}
	if out, _ := c.cachedCall("read", nil, read); out != "2" || calls != 2 {
		t.Fatalf("read cache survived failed mutation: out=%q calls=%d", out, calls)
	}

	started, release := make(chan struct{}), make(chan struct{})
	result := make(chan struct{})
	go func() {
		c.cachedCall("read", map[string]any{"inflight": true}, func() (string, error) {
			close(started)
			<-release
			return "stale", nil
		})
		close(result)
	}()
	<-started
	c.cachedCall("edit", nil, func() (string, error) { return "ok", nil })
	close(release)
	<-result
	callsBefore := calls
	if out, _ := c.cachedCall("read", map[string]any{"inflight": true}, read); out == "stale" || calls != callsBefore+1 {
		t.Fatalf("in-flight read repopulated invalidated cache: out=%q calls=%d", out, calls)
	}
}

func TestLoadMCPServers(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir) // guardrails confine writes to cwd
	p := filepath.Join(dir, ".mcp.json")
	writeFile(t, p, `{"mcpServers":{"fs":{"command":"mcp-fs","args":["--root","/tmp"]},"web":{"command":"mcp-web","lazy":true}}}`)
	servers, err := LoadMCPServers(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 2 || servers[0].Name != "fs" || servers[1].Name != "web" {
		t.Fatalf("servers wrong (want stable order fs,web): %+v", servers)
	}
	if servers[0].Command != "mcp-fs" || len(servers[0].Args) != 2 {
		t.Errorf("fs server parsed wrong: %+v", servers[0])
	}
	if servers[0].Lazy || !servers[1].Lazy {
		t.Errorf("lazy flag parsed wrong: fs=%v web=%v", servers[0].Lazy, servers[1].Lazy)
	}
	// Missing file → (nil, nil).
	if s, err := LoadMCPServers(filepath.Join(dir, "nope.json")); err != nil || s != nil {
		t.Errorf("missing file should be (nil,nil), got %v %v", s, err)
	}
}

// TestRPCCallRoundTrip drives rpcConn over in-memory pipes against a fake server,
// exercising serve + write framing + readLoop + call response routing.
func TestRPCCallRoundTrip(t *testing.T) {
	cr, cw := io.Pipe() // client → server
	sr, sw := io.Pipe() // server → client
	c := &rpcConn{stdin: cw, stdout: sr, pending: map[int]chan json.RawMessage{}, closed: make(chan struct{})}
	c.serve()

	go func() {
		rd := bufio.NewReader(cr)
		msg, err := readRPCMessage(rd)
		if err != nil {
			return
		}
		var m struct {
			ID int `json:"id"`
		}
		_ = json.Unmarshal(msg, &m)
		resp := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"ok":true}}`, m.ID)
		fmt.Fprintf(sw, "Content-Length: %d\r\n\r\n%s", len(resp), resp)
	}()

	res, err := c.call(context.Background(), "ping", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(res), `"ok":true`) {
		t.Errorf("unexpected result: %s", res)
	}
}
