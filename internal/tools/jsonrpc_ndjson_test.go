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
