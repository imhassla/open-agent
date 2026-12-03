package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/memory"
	"github.com/imhassla/open-agent/internal/tools"
)

func lazyFixture() *tools.MCPClient {
	return tools.NewMCPClientForTest("vectorcraft", true, []tools.MCPTool{
		{Name: "draw_shape", Description: "Create a live shape.\nLong second line.", InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{"shape": map[string]any{"type": "string"}}}},
		{Name: "export", Description: "Export the active document", InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}},
	})
}

// A lazy server registers exactly two meta tools, never its catalog.
func TestRegisterMCPLazyExposesMetaToolsOnly(t *testing.T) {
	r := NewRegistry()
	RegisterMCP(r, []*tools.MCPClient{lazyFixture()})
	names := r.Names()
	if len(names) != 2 {
		t.Fatalf("lazy server registered %v, want exactly __tools and __call", names)
	}
	if _, ok := r.Get("vectorcraft__tools"); !ok {
		t.Fatal("missing vectorcraft__tools")
	}
	call, ok := r.Get("vectorcraft__call")
	if !ok {
		t.Fatal("missing vectorcraft__call")
	}
	if _, ok := r.Get("vectorcraft__draw_shape"); ok {
		t.Fatal("catalog tool leaked into a lazy registration")
	}
	// The __call description names the catalog so the model can pick without a listing.
	if !strings.Contains(call.Def.Function.Description, "draw_shape") {
		t.Fatalf("__call description should list tool names: %q", call.Def.Function.Description)
	}
	// Unknown tool name → readable error pointing at __tools (no transport needed).
	if _, err := call.Handler(context.Background(), map[string]any{"name": "nope"}); err == nil || !strings.Contains(err.Error(), "vectorcraft__tools") {
		t.Fatalf("unknown tool should point at the listing: %v", err)
	}
}

// __tools lists compactly (first description line, truncated) and returns one
// tool's full schema on request.
func TestLazyToolsListing(t *testing.T) {
	r := NewRegistry()
	RegisterMCP(r, []*tools.MCPClient{lazyFixture()})
	lister, _ := r.Get("vectorcraft__tools")
	out, err := lister.Handler(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "draw_shape(shape?) — Create a live shape.") || strings.Contains(out, "Long second line") {
		t.Fatalf("listing should carry a signature and the first description line only: %q", out)
	}
	if !strings.Contains(out, "export(path?) — Export the active document") {
		t.Fatalf("listing missing export: %q", out)
	}
	out, err = lister.Handler(context.Background(), map[string]any{"name": "draw_shape"})
	if err != nil || !strings.Contains(out, `"shape"`) || !strings.Contains(out, "input_schema:") {
		t.Fatalf("schema lookup = %q, %v", out, err)
	}
	// A namespaced name ("vectorcraft__draw_shape") resolves too.
	if out2, err := lister.Handler(context.Background(), map[string]any{"name": "vectorcraft__draw_shape"}); err != nil || out2 != out {
		t.Fatalf("namespaced lookup = %q, %v", out2, err)
	}
	if _, err := lister.Handler(context.Background(), map[string]any{"name": "nope"}); err == nil {
		t.Fatal("unknown name should error")
	}
}

func TestLazyToolsFilter(t *testing.T) {
	r := NewRegistry()
	RegisterMCP(r, []*tools.MCPClient{lazyFixture()})
	lister, _ := r.Get("vectorcraft__tools")
	out, err := lister.Handler(context.Background(), map[string]any{"filter": "EXPORT"})
	if err != nil || !strings.Contains(out, "export(path?)") || strings.Contains(out, "draw_shape") || !strings.Contains(out, "1 of 2 tools match") {
		t.Fatalf("filter = %q, %v", out, err)
	}
	// An empty match answers with the full listing instead of an error (saves
	// the worker's inevitable "list without filter" step).
	out, err = lister.Handler(context.Background(), map[string]any{"filter": "zzz"})
	if err != nil || !strings.Contains(out, `matches "zzz"`) || !strings.Contains(out, "draw_shape(shape?)") || !strings.Contains(out, "export(path?)") {
		t.Fatalf("empty filter should return the full listing: %q, %v", out, err)
	}
}

// Successful __call arguments are remembered per tool and shown in the listing
// of later runs; nothing is remembered without a store.
func TestLazyExamplesMemory(t *testing.T) {
	mem, err := memory.Open(filepath.Join(t.TempDir(), "memory.json"))
	if err != nil {
		t.Fatal(err)
	}
	ex := &lazyExamples{srv: "vectorcraft", mem: mem}
	if ex.render("") != "" {
		t.Fatal("fresh store should render nothing")
	}
	ex.remember("draw_shape", map[string]any{"shape": "rectangle", "x": 0}, nil)
	ex.remember("draw_shape", map[string]any{"shape": "ellipse"}, nil) // latest wins
	ex.remember("export", map[string]any{"path": "a.png"}, nil)
	ex.remember("huge", map[string]any{"blob": strings.Repeat("x", 900)}, nil) // too long to show
	// A degenerate success (required property missing) is not an example.
	ex.remember("batch", map[string]any{}, map[string]any{"required": []any{"commands"}})
	out := ex.render("")
	if !strings.Contains(out, `draw_shape {"shape":"ellipse"}`) || strings.Contains(out, "rectangle") ||
		!strings.Contains(out, `export {"path":"a.png"}`) || strings.Contains(out, "huge") || strings.Contains(out, "batch") {
		t.Fatalf("render = %q", out)
	}
	if one := ex.render("export"); !strings.Contains(one, "export") || strings.Contains(one, "draw_shape") {
		t.Fatalf("per-tool render = %q", one)
	}
	// Entries are namespaced per server.
	other := &lazyExamples{srv: "pdfcraft", mem: mem}
	if other.render("") != "" {
		t.Fatal("another server must not see vectorcraft's examples")
	}
	// Nil store: silent no-op.
	none := &lazyExamples{srv: "x"}
	none.remember("t", map[string]any{}, nil)
	if none.render("") != "" {
		t.Fatal("nil store renders nothing")
	}
	// Wired through the registry: the listing shows the examples.
	r := NewRegistry()
	RegisterMCPWithMemory(r, []*tools.MCPClient{lazyFixture()}, mem)
	lister, _ := r.Get("vectorcraft__tools")
	listing, _ := lister.Handler(context.Background(), map[string]any{})
	if !strings.Contains(listing, "Calls that worked in earlier runs") || !strings.Contains(listing, `export {"path":"a.png"}`) {
		t.Fatalf("listing lacks examples: %q", listing)
	}
}

func TestSchemaSignature(t *testing.T) {
	s := map[string]any{
		"properties": map[string]any{"z": 1, "doc": 1, "a": 1, "page": 1},
		"required":   []any{"doc", "page"},
	}
	if got := schemaSignature(s, 10); got != "doc, page, a?, z?" {
		t.Fatalf("signature = %q", got)
	}
	if got := schemaSignature(s, 2); got != "doc, page, …" {
		t.Fatalf("capped signature = %q", got)
	}
	if got := schemaSignature(nil, 10); got != "" {
		t.Fatalf("nil schema = %q", got)
	}
}

// __call resolves the mistakes workers actually make instead of charging a
// retry step: the meta tool's own name, and the namespaced tool name.
func TestLazyCallNameNormalization(t *testing.T) {
	r := NewRegistry()
	RegisterMCP(r, []*tools.MCPClient{lazyFixture()})
	call, _ := r.Get("vectorcraft__call")
	out, err := call.Handler(context.Background(), map[string]any{"name": "vectorcraft__tools"})
	if err != nil || !strings.Contains(out, "draw_shape(shape?)") {
		t.Fatalf("meta name should answer with the listing: %q, %v", out, err)
	}
	_, err = call.Handler(context.Background(), map[string]any{"name": "vectorcraft__call"})
	if err == nil || !strings.Contains(err.Error(), `"draw_shape"`) {
		t.Fatalf("__call as name should explain with an example: %v", err)
	}
	// "parameters" is accepted as an alias of "arguments" (the call reaches the
	// transport instead of failing on a missing-required-field server error).
	func() {
		defer func() { recover() }()
		_, err := call.Handler(context.Background(), map[string]any{"name": "export", "parameters": map[string]any{"path": "x"}})
		if err != nil && strings.Contains(err.Error(), "no tool") {
			t.Fatalf("alias must resolve: %v", err)
		}
	}()
	// Namespaced real tool: resolves past the prefix (and then fails only on the
	// missing transport, proving it reached CallTool rather than "no tool").
	defer func() { recover() }()
	_, err = call.Handler(context.Background(), map[string]any{"name": "vectorcraft__export", "arguments": map[string]any{"path": "x"}})
	if err != nil && strings.Contains(err.Error(), "no tool") {
		t.Fatalf("namespaced name must resolve: %v", err)
	}
}

// A non-lazy client still registers its full catalog (regression guard).
func TestRegisterMCPEagerUnchanged(t *testing.T) {
	r := NewRegistry()
	cl := tools.NewMCPClientForTest("pdfcraft", false, lazyFixture().Tools())
	RegisterMCP(r, []*tools.MCPClient{cl})
	for _, want := range []string{"pdfcraft__draw_shape", "pdfcraft__export"} {
		if _, ok := r.Get(want); !ok {
			t.Fatalf("eager registration missing %s: %v", want, r.Names())
		}
	}
	if _, ok := r.Get("pdfcraft__call"); ok {
		t.Fatal("eager client must not get meta tools")
	}
}

func TestSanitizeToolNameAvoidsCollisions(t *testing.T) {
	pairs := [][2]string{
		{"server/name__tool", "server?name__tool"},
		{strings.Repeat("a", 70) + "x", strings.Repeat("a", 70) + "y"},
	}
	for _, pair := range pairs {
		gotA, gotB := sanitizeToolName(pair[0]), sanitizeToolName(pair[1])
		if gotA == gotB {
			t.Fatalf("distinct names collided: %q", gotA)
		}
		if len(gotA) > 64 || len(gotB) > 64 {
			t.Fatalf("name exceeds provider limit: %q %q", gotA, gotB)
		}
	}
	if got := sanitizeToolName("plain_name"); got != "plain_name" {
		t.Fatalf("unchanged safe name = %q", got)
	}
}

func TestFilterMCPServers(t *testing.T) {
	servers := []tools.MCPServer{{Name: "pdfcraft"}, {Name: "vectorcraft"}, {Name: "gridcraft"}}
	kept, missing := tools.FilterMCPServers(servers, []string{"gridcraft", " pdfcraft ", "nope"})
	if len(kept) != 2 || kept[0].Name != "pdfcraft" || kept[1].Name != "gridcraft" {
		t.Fatalf("kept = %+v", kept)
	}
	if len(missing) != 1 || missing[0] != "nope" {
		t.Fatalf("missing = %v", missing)
	}
	if all, m := tools.FilterMCPServers(servers, nil); len(all) != 3 || m != nil {
		t.Fatalf("empty filter must keep all: %+v %v", all, m)
	}
}

// Mutating MCP tools count as "applied a change" for the apply guard; read-only
// ones (server annotation) do not — for both registration styles.
func TestMCPToolsApplyFlag(t *testing.T) {
	ts := []tools.MCPTool{
		{Name: "save_document", InputSchema: map[string]any{"type": "object"}},
		{Name: "get_text", Annotations: map[string]any{"readOnlyHint": true}, InputSchema: map[string]any{"type": "object"}},
	}
	r := NewRegistry()
	RegisterMCP(r, []*tools.MCPClient{tools.NewMCPClientForTest("w", false, ts)})
	if tl, _ := r.Get("w__save_document"); !tl.Applies {
		t.Error("eager mutating tool must apply")
	}
	if tl, _ := r.Get("w__get_text"); tl.Applies {
		t.Error("eager read-only tool must not apply")
	}
	r = NewRegistry()
	RegisterMCP(r, []*tools.MCPClient{tools.NewMCPClientForTest("w", true, ts)})
	call, _ := r.Get("w__call")
	if !call.Applies || call.AppliesWhen == nil {
		t.Fatal("lazy __call must be conditionally applying")
	}
	if !call.AppliesWhen(map[string]any{"name": "save_document"}) || !call.AppliesWhen(map[string]any{"name": "w__save_document"}) {
		t.Error("mutating name should apply")
	}
	if call.AppliesWhen(map[string]any{"name": "get_text"}) || call.AppliesWhen(map[string]any{"name": "nope"}) {
		t.Error("read-only or unknown name must not apply")
	}
}
