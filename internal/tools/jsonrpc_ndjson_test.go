package tools

import (
	"bufio"
	"context"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A spec-compliant MCP server speaks newline-delimited JSON on stdio and never
// emits Content-Length headers. Regression: the client used to WRITE LSP frames
// (so such a server never saw a parseable request) and the reader REQUIRED a
// header (so a bare JSON line would have stalled it). This fake server answers
// an NDJSON request with an NDJSON response, exercising both directions.
func TestRPCConnNewlineDelimitedRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh fixture")
	}
	// Echo back the request's id inside a result, one message per line, and
	// prove the request itself was a single JSON line (grep would fail on a
	// Content-Length header line).
	script := `read -r line
case "$line" in
  "{"*) id=$(printf '%s' "$line" | sed -E 's/.*"id":([0-9]+).*/\1/'); printf '{"jsonrpc":"2.0","id":%s,"result":{"ok":true}}\n' "$id" ;;
  *) printf '{"jsonrpc":"2.0","id":0,"error":{"code":-1,"message":"request was not a bare JSON line"}}\n' ;;
esac`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rc, err := dialRPC(ctx, nil, "sh", "-c", script)
	if err != nil {
		t.Fatal(err)
	}
	rc.ndjson = true
	rc.serve()
	defer rc.shutdown(cancel)

	res, err := rc.call(ctx, "initialize", map[string]any{"protocolVersion": "2024-11-05"})
	if err != nil {
		t.Fatalf("ndjson round trip failed: %v", err)
	}
	if !strings.Contains(string(res), `"ok":true`) {
		t.Fatalf("unexpected response: %s", res)
	}
}

// The reader auto-detects framing per message, so Content-Length (LSP) frames
// and bare JSON lines (MCP) are both understood — even interleaved.
func TestReadRPCMessageAutoDetectsFraming(t *testing.T) {
	ndjson := `{"jsonrpc":"2.0","id":1,"result":1}` + "\n"
	lsp := "Content-Length: 35\r\n\r\n" + `{"jsonrpc":"2.0","id":2,"result":2}`
	rd := bufio.NewReader(strings.NewReader(ndjson + "\n" + lsp + ndjson))
	for i, want := range []string{`"id":1`, `"id":2`, `"id":1`} {
		msg, err := readRPCMessage(rd)
		if err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		if !strings.Contains(string(msg), want) {
			t.Fatalf("message %d = %s, want %s", i, msg, want)
		}
	}
}

// Review-suggested edge cases: EOF without a trailing newline, a line far
// beyond bufio's default buffer (guards against a future Scanner/ReadLine
// swap that would truncate), CRLF noise before a Content-Length frame (a
// genuine improvement over the old reader), and stdout banner noise from a
// print()-happy server before its first frame.
func TestReadRPCMessageEdgeCases(t *testing.T) {
	j := func(id int) string { return `{"jsonrpc":"2.0","id":` + itoa(id) + `,"result":1}` }

	// EOF without trailing newline: both messages, then EOF.
	rd := bufio.NewReader(strings.NewReader(j(1) + "\n" + j(2)))
	for _, id := range []int{1, 2} {
		msg, err := readRPCMessage(rd)
		if err != nil || !strings.Contains(string(msg), `"id":`+itoa(id)) {
			t.Fatalf("eof case id %d: %s %v", id, msg, err)
		}
	}
	if _, err := readRPCMessage(rd); err == nil {
		t.Fatal("expected EOF after last message")
	}

	// Oversized single line (>> 4096) survives intact, next small message too.
	big := `{"jsonrpc":"2.0","id":7,"result":"` + strings.Repeat("x", 1<<17) + `"}`
	rd = bufio.NewReader(strings.NewReader(big + "\n" + j(8) + "\n"))
	msg, err := readRPCMessage(rd)
	if err != nil || len(msg) != len(big) {
		t.Fatalf("oversized line truncated: len=%d want %d err=%v", len(msg), len(big), err)
	}
	if msg, err = readRPCMessage(rd); err != nil || !strings.Contains(string(msg), `"id":8`) {
		t.Fatalf("message after oversized line lost: %s %v", msg, err)
	}

	// CRLF before a Content-Length frame (old reader died with "missing content-length").
	body := j(9)
	rd = bufio.NewReader(strings.NewReader("\r\n" + "Content-Length: " + itoa(len(body)) + "\r\n\r\n" + body))
	if msg, err = readRPCMessage(rd); err != nil || !strings.Contains(string(msg), `"id":9`) {
		t.Fatalf("CRLF-before-header: %s %v", msg, err)
	}

	// Startup banner on stdout before the first frame is skipped as noise.
	rd = bufio.NewReader(strings.NewReader("Starting server on stdio\n" + "Content-Length: " + itoa(len(body)) + "\r\n\r\n" + body))
	if msg, err = readRPCMessage(rd); err != nil || !strings.Contains(string(msg), `"id":9`) {
		t.Fatalf("banner-before-header: %s %v", msg, err)
	}
}
