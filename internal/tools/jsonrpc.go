package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
)

// rpcConn is a minimal JSON-RPC 2.0 client over a subprocess's stdio — the
// shared transport for the LSP bridge and the MCP client. The two protocols
// frame differently: LSP uses Content-Length headers, the MCP stdio transport
// is newline-delimited JSON (one message per line). The WRITER follows the
// connection's declared framing (ndjson); the READER auto-detects per message,
// so a server that answers in either style is understood. After dialRPC, set
// onNotify (optional), then call serve() to start the read loop (split so a
// notification can't arrive before its handler is wired).
type rpcConn struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   io.Reader
	ndjson   bool       // write newline-delimited JSON (MCP) instead of Content-Length frames (LSP)
	wmu      sync.Mutex // serializes writes to stdin
	mu       sync.Mutex // protects nextID + pending
	nextID   int
	pending  map[int]chan json.RawMessage
	closed   chan struct{}
	onNotify func(method string, params json.RawMessage) // optional notification sink
}

// dialRPC spawns the server. env (nil = inherit) sets the child environment —
// MCP servers often need credentials/PATH entries passed through.
//
// The server runs in its own process group (groupCmd): the terminal delivers
// Ctrl-C to the whole FOREGROUND group, so a server sharing ours died with the
// first interrupt of an interactive session, and every later call to its tools
// failed on a closed pipe. Its lifetime is ours to end (shutdown → ctx cancel →
// group kill), not the terminal's.
func dialRPC(ctx context.Context, env []string, name string, args ...string) (*rpcConn, error) {
	cmd := groupCmd(ctx, "", name, args...)
	if env != nil {
		cmd.Env = env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &rpcConn{
		cmd:     cmd,
		stdin:   stdin,
		stdout:  stdout,
		pending: map[int]chan json.RawMessage{},
		closed:  make(chan struct{}),
	}, nil
}

// serve starts the read loop. Set onNotify before calling it.
func (c *rpcConn) serve() { go c.readLoop(bufio.NewReader(c.stdout)) }

// shutdown closes stdin, cancels the process context (killing it), then Wait()s to
// reap it — without Wait the process becomes a zombie and its stdout FD leaks.
func (c *rpcConn) shutdown(cancel context.CancelFunc) {
	_ = c.stdin.Close()
	cancel()
	if c.cmd != nil {
		_ = c.cmd.Wait()
	}
}

func (c *rpcConn) readLoop(rd *bufio.Reader) {
	for {
		msg, err := readRPCMessage(rd)
		if err != nil {
			close(c.closed)
			return
		}
		var m struct {
			ID     *json.RawMessage `json:"id"`
			Method string           `json:"method"`
			Params json.RawMessage  `json:"params"`
		}
		_ = json.Unmarshal(msg, &m)
		switch {
		case m.ID != nil && m.Method != "":
			// server -> client request. LSP: reply null — the correct answer for
			// client/registerCapability and window/workDoneProgress/create. MCP:
			// we advertise no client capabilities, so only "ping" is answerable
			// ({}); everything else gets -32601 so the server learns the method is
			// unsupported instead of reading a bogus null result. Write from a
			// separate goroutine so the read loop never blocks on stdin
			// backpressure (a chatty server could otherwise deadlock both pipes).
			var id any
			_ = json.Unmarshal(*m.ID, &id)
			if !c.ndjson {
				go c.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": nil})
			} else if m.Method == "ping" {
				go c.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}})
			} else {
				go c.write(map[string]any{"jsonrpc": "2.0", "id": id,
					"error": map[string]any{"code": -32601, "message": "method not found"}})
			}
		case m.ID != nil:
			var idn int
			_ = json.Unmarshal(*m.ID, &idn)
			c.mu.Lock()
			ch := c.pending[idn]
			delete(c.pending, idn)
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
		case m.Method != "":
			if c.onNotify != nil {
				c.onNotify(m.Method, m.Params)
			}
		}
	}
}

// readRPCMessage reads one message in either framing. A message that starts
// with a JSON object/array byte is newline-delimited (the MCP stdio transport —
// a spec-compliant server such as pdfcraft-cli never emits headers, and the
// old header-only reader would have waited forever); anything else is parsed
// as Content-Length headers (LSP).
func readRPCMessage(rd *bufio.Reader) ([]byte, error) {
	for {
		b, err := rd.Peek(1)
		if err != nil {
			return nil, err
		}
		if b[0] == '\n' || b[0] == '\r' || b[0] == ' ' || b[0] == '\t' {
			_, _ = rd.ReadByte() // skip blank/whitespace between messages
			continue
		}
		if b[0] == '{' || b[0] == '[' {
			line, err := rd.ReadBytes('\n')
			if err != nil && len(line) == 0 {
				return nil, err
			}
			return []byte(strings.TrimRight(string(line), "\r\n")), nil
		}
		break
	}
	length := 0
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if length > 0 {
				break
			}
			continue // blank line before any header — keep looking
		}
		if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
			fmt.Sscanf(strings.TrimSpace(v), "%d", &length)
			continue
		}
		if !strings.Contains(line, ":") && length == 0 {
			// Not a header at all: stdout noise such as a server's startup banner
			// ("Starting server…" from a print()-happy MCP server). Skipping it
			// instead of waiting for a blank line keeps the stream alive — the
			// old loop would have stalled on such output until the ctx timeout.
			continue
		}
	}
	if length <= 0 {
		return nil, fmt.Errorf("missing content-length")
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(rd, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (c *rpcConn) write(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.ndjson {
		_, err = fmt.Fprintf(c.stdin, "%s\n", data)
		return err
	}
	_, err = fmt.Fprintf(c.stdin, "Content-Length: %d\r\n\r\n%s", len(data), data)
	return err
}

// call sends a request and waits for its response (or ctx/closed).
func (c *rpcConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	id := c.nextID
	c.nextID++
	ch := make(chan json.RawMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		c.dropPending(id)
		c.cancelRequest(id, method, ctx.Err())
		return nil, ctx.Err()
	case <-c.closed:
		c.dropPending(id)
		return nil, fmt.Errorf("rpc server closed unexpectedly")
	case msg := <-ch:
		var r struct {
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(msg, &r)
		if r.Error != nil {
			return nil, &rpcError{Code: r.Error.Code, Message: r.Error.Message}
		}
		return r.Result, nil
	}
}

// rpcError is a JSON-RPC error response; callers can inspect Code (e.g. -32601).
type rpcError struct {
	Code    int
	Message string
}

func (e *rpcError) Error() string { return "rpc error: " + e.Message }

// cancelRequest tells an MCP server a call was abandoned (ctx cancelled or timed
// out) so it can stop work. MCP only (LSP has its own $/cancelRequest), and never
// for initialize, which the spec forbids cancelling. Sent from a goroutine so a
// wedged server's full stdin pipe can't block the caller.
func (c *rpcConn) cancelRequest(id int, method string, cause error) {
	if !c.ndjson || method == "initialize" {
		return
	}
	reason := "request cancelled"
	if cause != nil {
		reason = cause.Error()
	}
	go c.notify("notifications/cancelled", map[string]any{"requestId": id, "reason": reason})
}

func (c *rpcConn) notify(method string, params any) {
	_ = c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// dropPending removes an abandoned request so the pending map doesn't grow on
// ctx-cancel / connection-close (the read loop's nil-check tolerates the race).
func (c *rpcConn) dropPending(id int) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}
