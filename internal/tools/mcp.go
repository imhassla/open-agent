package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// MCPServer is a configured MCP stdio server (command + args + extra env).
type MCPServer struct {
	Name    string
	Command string
	Args    []string
	Env     []string // extra "K=V" entries appended to the inherited environment
	// Lazy exposes the server to the model through two meta tools (<name>__tools
	// to list/describe, <name>__call to invoke) instead of registering every
	// tool's full schema — the per-request token cost drops from the whole
	// catalog (vectorcraft: 32 tools ≈ 7.6k tokens; six Craft servers ≈ 22k) to
	// ~300 tokens per server, at the price of one discovery call when a tool
	// is first needed (a skill recipe that carries the schemas avoids even that).
	Lazy bool
}

// MCPTool is a tool advertised by an MCP server (its JSON-Schema input included).
type MCPTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
}

// ReadOnly reports the server's own readOnlyHint annotation: the tool does not
// modify its environment. It does NOT mean "pure" — inspect_document is
// read-only yet answers differently after an edit — so it only licenses a cache
// that is dropped on the next mutating call to the same server.
func (t MCPTool) ReadOnly() bool {
	v, _ := t.Annotations["readOnlyHint"].(bool)
	return v
}

// MCPClient is a live connection to one MCP stdio server over the shared JSON-RPC
// transport (the same rpcConn the LSP bridge uses).
type MCPClient struct {
	Name   string
	Lazy   bool // see MCPServer.Lazy; may also be forced on by the caller (--mcp-lazy)
	rpc    *rpcConn
	cancel context.CancelFunc
	tools  []MCPTool

	// Read-only result cache, keyed by tool + canonical args, valid until the
	// next non-read-only call on this server. Cheap workers re-issue the same
	// lookup (wordcraft list_commands, 154 KB) several steps apart; the server
	// then does the work again and the whole text re-enters the context.
	mu         sync.Mutex
	readOnly   map[string]bool
	cache      map[string]string
	generation uint64

	// protocolVersion is what the server answered initialize with (it picks, per
	// spec); empty when the server was reached via server/discover.
	protocolVersion string
}

// NewMCPClientForTest builds a client with a fixed catalog and NO transport —
// only for exercising registration/listing logic in tests; CallTool would nil-deref.
func NewMCPClientForTest(name string, lazy bool, ts []MCPTool) *MCPClient {
	c := &MCPClient{Name: name, Lazy: lazy}
	c.setTools(ts)
	return c
}

func (c *MCPClient) setTools(ts []MCPTool) {
	c.tools = ts
	c.readOnly = make(map[string]bool, len(ts))
	for _, t := range ts {
		if t.ReadOnly() {
			c.readOnly[t.Name] = true
		}
	}
}

// FilterMCPServers keeps only the named servers (nil/empty names = all). Unknown
// names are reported so a typo in --mcp-servers doesn't silently disable a tool.
func FilterMCPServers(servers []MCPServer, names []string) ([]MCPServer, []string) {
	if len(names) == 0 {
		return servers, nil
	}
	want := map[string]bool{}
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			want[n] = true
		}
	}
	var out []MCPServer
	for _, s := range servers {
		if want[s.Name] {
			out = append(out, s)
			delete(want, s.Name)
		}
	}
	var missing []string
	for n := range want {
		missing = append(missing, n)
	}
	sort.Strings(missing)
	return out, missing
}

// mcpProtocolVersion is the revision we offer; older servers answer with theirs.
const (
	mcpProtocolVersion = "2025-06-18"
	mcpLegacyVersion   = "2024-11-05"
)

func initParams(version string) map[string]any {
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "open-agent", "version": "1"},
	}
}

// handshake negotiates the session. We offer 2025-06-18 and accept whatever
// version the server answers with (the server picks). Fallbacks:
//   - method-not-found on initialize → a 2026-07-28-style stateless server with
//     no handshake; retry once via server/discover and carry on (tolerant parsing
//     only — resultType is ignored, multi-round-trip requests are unsupported).
//   - any other error response (e.g. unsupported-version) → retry once offering
//     the legacy 2024-11-05.
//
// Transport errors (timeout, closed pipe) are not retried.
func (c *MCPClient) handshake(ctx context.Context) error {
	res, err := c.rpc.call(ctx, "initialize", initParams(mcpProtocolVersion))
	var re *rpcError
	if errors.As(err, &re) {
		if re.Code == -32601 {
			if _, derr := c.rpc.call(ctx, "server/discover", map[string]any{}); derr != nil {
				return fmt.Errorf("%w (server/discover: %v)", err, derr)
			}
			return nil // stateless: no initialized notification
		}
		res, err = c.rpc.call(ctx, "initialize", initParams(mcpLegacyVersion))
	}
	if err != nil {
		return err
	}
	var ir struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(res, &ir)
	c.protocolVersion = ir.ProtocolVersion
	c.rpc.notify("notifications/initialized", map[string]any{})
	return nil
}

// StartMCP spawns the server, runs the MCP initialize handshake, and lists its
// tools. The connection stays open until Close. The process is scoped to ctx.
func StartMCP(ctx context.Context, srv MCPServer) (*MCPClient, error) {
	cctx, cancel := context.WithCancel(ctx)
	var env []string
	if len(srv.Env) > 0 {
		env = append(os.Environ(), srv.Env...)
	}
	rc, err := dialRPC(cctx, env, srv.Command, srv.Args...)
	if err != nil {
		cancel()
		return nil, err
	}
	// The MCP stdio transport is newline-delimited JSON. Sending LSP-style
	// Content-Length frames here made spec-compliant servers (pdfcraft-cli)
	// silent until the 20s handshake timeout — only header-tolerant servers
	// ever worked.
	rc.ndjson = true
	rc.serve()
	c := &MCPClient{Name: srv.Name, Lazy: srv.Lazy, rpc: rc, cancel: cancel}
	// Bound the handshake so a live-but-silent server can't hang the whole CLI at
	// startup. The connection itself stays scoped to cctx (the run lifetime).
	hctx, hcancel := context.WithTimeout(cctx, 20*time.Second)
	defer hcancel()
	if err := c.handshake(hctx); err != nil {
		c.Close()
		return nil, fmt.Errorf("mcp %s initialize: %w", srv.Name, err)
	}
	ts, err := c.listTools(hctx)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("mcp %s tools/list: %w", srv.Name, err)
	}
	c.setTools(ts)
	return c, nil
}

// Tools returns the server's advertised tools (cached from the handshake).
func (c *MCPClient) Tools() []MCPTool { return c.tools }

// Close shuts down and reaps the server process.
func (c *MCPClient) Close() {
	if c.cancel != nil {
		c.rpc.shutdown(c.cancel)
	}
}

func (c *MCPClient) listTools(ctx context.Context) ([]MCPTool, error) {
	res, err := c.rpc.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	return parseMCPTools(res)
}

func parseMCPTools(res json.RawMessage) ([]MCPTool, error) {
	var r struct {
		Tools []MCPTool `json:"tools"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return nil, err
	}
	return r.Tools, nil
}

// CallTool invokes an MCP tool and returns its content rendered as text. Images,
// audio and blob resources are saved under .open-agent/mcp-media/ and referenced
// by path (see renderMCPResult). Read-only tools (per the server's annotations)
// are served from the client's cache when called again with the same arguments
// before any mutating call.
func (c *MCPClient) CallTool(ctx context.Context, name string, args map[string]any) (string, error) {
	return c.cachedCall(name, args, func() (string, error) {
		res, err := c.rpc.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
		if err != nil {
			return "", err
		}
		return renderMCPResult(c.Name, name, res)
	})
}

// cacheRepeatMin is the result size from which a cache hit answers with a short
// preview plus a pointer to the earlier call instead of the full text — the
// point is to keep a large listing from entering the context twice. Smaller
// results are repeated verbatim (a pointer would cost about as much).
const cacheRepeatMin = 4 << 10

func (c *MCPClient) cachedCall(name string, args map[string]any, do func() (string, error)) (string, error) {
	if !c.readOnly[name] {
		c.mu.Lock()
		c.generation++
		c.cache = nil
		c.mu.Unlock()
		return do()
	}
	key := name + "\x00" + canonicalArgs(args)
	c.mu.Lock()
	hit, ok := c.cache[key]
	generation := c.generation
	c.mu.Unlock()
	if ok {
		if len(hit) < cacheRepeatMin {
			return hit, nil
		}
		return fmt.Sprintf("%s\n…[%d more bytes omitted: identical to your earlier %s call this run — nothing on %s changed in between, reuse that result]",
			hit[:cacheRepeatMin/4], len(hit)-cacheRepeatMin/4, name, c.Name), nil
	}
	out, err := do()
	if err != nil {
		return out, err
	}
	c.mu.Lock()
	if c.generation == generation {
		if c.cache == nil {
			c.cache = map[string]string{}
		}
		c.cache[key] = out
	}
	c.mu.Unlock()
	return out, nil
}

func canonicalArgs(args map[string]any) string {
	b, err := json.Marshal(args) // map keys marshal sorted
	if err != nil {
		return fmt.Sprint(args)
	}
	return string(b)
}

func parseMCPToolResult(res json.RawMessage) (string, error) {
	return renderMCPResult("mcp", "tool", res)
}

// mcpMediaDir is where binary MCP content lands, relative to the working dir.
const (
	mcpMediaDir      = ".open-agent/mcp-media"
	maxMCPMediaBytes = 32 << 20 // decoded; larger blobs are reported, not saved
)

// renderMCPResult flattens a tools/call result into text for the model:
//   - text parts verbatim; embedded text resources contribute their text;
//   - image/audio parts and blob resources are written to mcpMediaDir and
//     replaced by "[image saved: <path>, <mime>, <bytes>]";
//   - resource_link parts render as "[resource: <name> <uri>]";
//   - with no text part at all, structuredContent is rendered as compact JSON
//     (capped like other tool output);
//   - isError surfaces as a tool error. Extra fields (resultType from
//     2026-07-28 servers, _meta) are ignored.
func renderMCPResult(server, tool string, res json.RawMessage) (string, error) {
	var r struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
			URI      string `json:"uri"`
			Name     string `json:"name"`
			Resource *struct {
				URI      string `json:"uri"`
				MimeType string `json:"mimeType"`
				Text     string `json:"text"`
				Blob     string `json:"blob"`
			} `json:"resource"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		IsError    bool            `json:"isError"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return "", err
	}
	var lines []string
	hasText := false
	for _, part := range r.Content {
		switch part.Type {
		case "image", "audio":
			kind := part.Type
			lines = append(lines, saveMCPMedia(server, tool, kind, part.MimeType, part.Data))
		case "resource":
			if part.Resource == nil {
				continue
			}
			if part.Resource.Text != "" {
				hasText = true
				lines = append(lines, part.Resource.Text)
			} else if part.Resource.Blob != "" {
				lines = append(lines, saveMCPMedia(server, tool, "resource", part.Resource.MimeType, part.Resource.Blob))
			}
		case "resource_link":
			l := "[resource: " + part.Name + " " + part.URI + "]"
			lines = append(lines, strings.Join(strings.Fields(l), " "))
		default:
			if part.Text != "" {
				hasText = true
				lines = append(lines, part.Text)
			}
		}
	}
	if !hasText && len(r.Structured) > 0 && string(r.Structured) != "null" {
		var buf bytes.Buffer
		if json.Compact(&buf, r.Structured) == nil {
			lines = append(lines, buf.String())
		}
	}
	out := capMCPOutput(strings.TrimRight(strings.Join(lines, "\n"), "\n"))
	if r.IsError {
		return "", fmt.Errorf("mcp tool error: %s", out)
	}
	if out == "" {
		out = "(no content)"
	}
	return out, nil
}

// maxMCPBytes caps one tool result before it enters the conversation. MCP
// servers happily return whole reference manuals (wordcraft list_commands:
// 154 KB ≈ 45k tokens) and, unlike bash output, nothing bounded them — one such
// call then rode along in EVERY later request (a 10-step docx run went from
// $0.006 to $0.054). Head-biased: reference dumps carry the useful part first.
const maxMCPBytes = 24 << 10

func capMCPOutput(s string) string {
	if len(s) <= maxMCPBytes {
		return s
	}
	head, tail := maxMCPBytes*5/6, maxMCPBytes/6
	return fmt.Sprintf("%s\n…[%d bytes capped — ask the tool for a specific item instead of the whole listing]…\n%s",
		s[:head], len(s)-head-tail, s[len(s)-tail:])
}

var reMediaUnsafe = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

// saveMCPMedia decodes base64 data into a fresh file under mcpMediaDir (write
// confined like every other mutating tool) and returns the line shown to the
// model. Failures are reported inline rather than failing the whole call — the
// text parts of the result are still useful.
func saveMCPMedia(server, tool, kind, mime, b64 string) string {
	if b64 == "" {
		return fmt.Sprintf("[%s omitted: empty data, %s]", kind, mime)
	}
	if base64.StdEncoding.DecodedLen(len(b64)) > maxMCPMediaBytes {
		return fmt.Sprintf("[%s not saved: larger than %d bytes, %s]", kind, maxMCPMediaBytes, mime)
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		if data, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(b64, "=")); err != nil {
			return fmt.Sprintf("[%s not saved: invalid base64, %s]", kind, mime)
		}
	}
	base := strings.Trim(reMediaUnsafe.ReplaceAllString(server+"-"+tool, "_"), "_")
	ext := mcpMediaExt(mime)
	for n := 1; n < 10000; n++ {
		path := filepath.Join(mcpMediaDir, fmt.Sprintf("%s-%d.%s", base, n, ext))
		if err := ConfineWrite(path); err != nil {
			return fmt.Sprintf("[%s not saved: %v]", kind, err)
		}
		if err := os.MkdirAll(mcpMediaDir, 0o755); err != nil {
			return fmt.Sprintf("[%s not saved: %v]", kind, err)
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue // keep earlier results; take the next free index
		}
		if err != nil {
			return fmt.Sprintf("[%s not saved: %v]", kind, err)
		}
		_, werr := f.Write(data)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return fmt.Sprintf("[%s not saved: %v]", kind, werr)
		}
		return fmt.Sprintf("[%s saved: %s, %s, %d bytes]", kind, path, mime, len(data))
	}
	return fmt.Sprintf("[%s not saved: too many files in %s]", kind, mcpMediaDir)
}

func mcpMediaExt(mime string) string {
	m := strings.ToLower(strings.TrimSpace(strings.SplitN(mime, ";", 2)[0]))
	switch m {
	case "image/png":
		return "png"
	case "image/jpeg", "image/jpg":
		return "jpg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	case "image/svg+xml":
		return "svg"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return "wav"
	case "audio/ogg":
		return "ogg"
	case "application/pdf":
		return "pdf"
	}
	if i := strings.LastIndex(m, "/"); i >= 0 {
		if sub := reMediaUnsafe.ReplaceAllString(m[i+1:], ""); sub != "" && len(sub) <= 8 {
			return sub
		}
	}
	return "bin"
}

// LoadMCPServers reads an .mcp.json config ({"mcpServers": {name: {command,args}}})
// and returns the servers in stable name order. Missing file → (nil, nil).
func LoadMCPServers(path string) ([]MCPServer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var cfg struct {
		MCPServers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
			Lazy    bool              `json:"lazy"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	var out []MCPServer
	for name, s := range cfg.MCPServers {
		if s.Command == "" {
			continue
		}
		var env []string
		for k, v := range s.Env {
			env = append(env, k+"="+v)
		}
		sort.Strings(env) // stable
		out = append(out, MCPServer{Name: name, Command: s.Command, Args: s.Args, Env: env, Lazy: s.Lazy})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
