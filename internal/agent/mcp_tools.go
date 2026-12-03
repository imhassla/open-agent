package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/memory"
	"github.com/imhassla/open-agent/internal/tools"
)

var reToolUnsafe = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// sanitizeToolName makes a namespaced MCP tool name safe for providers that
// restrict function-name charset/length (commonly [a-zA-Z0-9_-], <=64 chars). The
// handler still dispatches by the ORIGINAL MCP tool name, so this only affects the
// name advertised to the model.
func sanitizeToolName(s string) string {
	clean := reToolUnsafe.ReplaceAllString(s, "_")
	if clean == s && len(clean) <= 64 {
		return clean
	}
	// Replacing and truncating is not injective ("a.b" and "a?b" both become
	// "a_b"), and a collision would silently overwrite one tool with another in
	// the registry — so any name that had to change gets a short hash of the
	// ORIGINAL appended.
	sum := sha256.Sum256([]byte(s))
	suffix := "_" + hex.EncodeToString(sum[:])[:12]
	if limit := 64 - len(suffix); len(clean) > limit {
		clean = clean[:limit]
	}
	return clean + suffix
}

// RegisterMCP registers every tool advertised by the given MCP clients into the
// registry, namespaced as "<server>__<tool>" (sanitized) to avoid colliding with
// builtins. Each handler forwards the call over the live MCP connection.
func RegisterMCP(r *Registry, clients []*tools.MCPClient) {
	RegisterMCPWithMemory(r, clients, nil)
}

// RegisterMCPWithMemory is RegisterMCP with the shared memory store: lazy
// servers then remember every call that succeeded (key mcp:<server>:<tool>,
// the arguments used) and show those working examples in their listing, so a
// later run drives a tool it has used before without any discovery step.
func RegisterMCPWithMemory(r *Registry, clients []*tools.MCPClient, mem *memory.Store) {
	for _, cl := range clients {
		if cl.Lazy {
			registerLazyMCP(r, cl, mem)
			continue
		}
		for _, mt := range cl.Tools() {
			cl, mt := cl, mt
			params := mt.InputSchema
			if params == nil {
				params = obj(props{})
			}
			r.Register(Tool{
				Def: llm.Tool{Type: "function", Function: llm.ToolFunction{
					Name:        sanitizeToolName(cl.Name + "__" + mt.Name),
					Description: mt.Description,
					Parameters:  params,
				}},
				// A mutating MCP tool (anything the server does not annotate
				// read-only) counts as the worker's "applied a change": the
				// document it writes IS the deliverable. Without this the apply
				// guard nudged workers that had just saved a .docx through the
				// server into "writing the change to disk" with edit_file.
				Applies: !mt.ReadOnly(),
				Handler: func(ctx context.Context, a map[string]any) (string, error) {
					args, dropped := repairArgs(a, params)
					out, err := cl.CallTool(ctx, mt.Name, args)
					return noteDropped(out, err, dropped)
				},
			})
		}
	}
}

// registerLazyMCP exposes one server through two meta tools instead of its whole
// catalog: <srv>__tools lists names + one-line descriptions (or one tool's full
// input schema when `name` is given) and <srv>__call invokes a tool by name with
// an arguments object, repaired against that tool's schema exactly like a
// directly-registered tool. The model pays ~300 tokens per server per request
// instead of the catalog (7.6k for vectorcraft, ~22k for six Craft servers) and
// one extra call the first time it needs a schema it doesn't already know.
func registerLazyMCP(r *Registry, cl *tools.MCPClient, mem *memory.Store) {
	catalog := cl.Tools()
	byName := make(map[string]tools.MCPTool, len(catalog))
	names := make([]string, 0, len(catalog))
	for _, mt := range catalog {
		byName[mt.Name] = mt
		names = append(names, mt.Name)
	}
	srv := cl.Name
	examples := &lazyExamples{srv: srv, mem: mem}
	r.Register(Tool{
		Def: llm.Tool{Type: "function", Function: llm.ToolFunction{
			Name: sanitizeToolName(srv + "__tools"),
			Description: "List the " + strconv.Itoa(len(catalog)) + " tools of the " + srv + " MCP server (name(params) + one-line description, " +
				"plus calls that worked in earlier runs), narrowed by filter (substring of name/description) when given; " +
				"or pass name to get ONE tool's full input schema. Then invoke with " + sanitizeToolName(srv+"__call") + ".",
			Parameters: obj(props{
				"name":   str("Tool name to describe in full (optional)"),
				"filter": str("Only list tools whose name or description contains this text, case-insensitive (optional; use on big catalogs)"),
			}),
		}},
		Handler: func(_ context.Context, a map[string]any) (string, error) {
			out, err := lazyToolsListing(srv, catalog, byName, argStr(a, "name"), argStr(a, "filter"))
			if err != nil {
				return "", err
			}
			if ex := examples.render(strings.TrimPrefix(argStr(a, "name"), srv+"__")); ex != "" {
				out += "\n\n" + ex
			}
			return out, nil
		},
	})
	r.Register(Tool{
		Def: llm.Tool{Type: "function", Function: llm.ToolFunction{
			Name: sanitizeToolName(srv + "__call"),
			Description: "Invoke a tool of the " + srv + " MCP server by name with an arguments OBJECT matching its schema " +
				"(see " + sanitizeToolName(srv+"__tools") + "). Tools: " + truncate(strings.Join(names, ", "), 400),
			Parameters: obj(props{
				"name":      str("Exact tool name"),
				"arguments": map[string]any{"type": "object", "description": "The tool's arguments (a JSON object, never a string)"},
			}, "name"),
		}},
		// Counts as an applied change when the named tool is not read-only (see
		// the eager registration above for why).
		Applies: true,
		AppliesWhen: func(a map[string]any) bool {
			mt, ok := byName[strings.TrimPrefix(argStr(a, "name"), srv+"__")]
			return ok && !mt.ReadOnly()
		},
		Handler: func(ctx context.Context, a map[string]any) (string, error) {
			// Workers namespace the name the way the meta tools are named
			// ("wordcraft__type_text") or pass the meta tool itself
			// ("wordcraft__tools"); both cost a blind retry step unless resolved here.
			name := strings.TrimPrefix(argStr(a, "name"), srv+"__")
			switch name {
			case "tools":
				return lazyToolsListing(srv, catalog, byName, "", "")
			case "call":
				return "", fmt.Errorf("%s invokes a %s tool by the tool's OWN name (e.g. %q), not %q; call %s to list them",
					sanitizeToolName(srv+"__call"), srv, firstName(names), name, sanitizeToolName(srv+"__tools"))
			}
			mt, ok := byName[name]
			if !ok {
				return "", fmt.Errorf("%s has no tool %q; call %s to list them", srv, name, sanitizeToolName(srv+"__tools"))
			}
			// Workers also spell the object "parameters"/"params"/"args" (observed:
			// gpt-5.6-luna sending `parameters` to a meta tool whose schema says
			// `arguments`); accept the aliases rather than charge a retry step.
			raw := a["arguments"]
			for _, alias := range []string{"parameters", "params", "args"} {
				if raw == nil {
					raw = a[alias]
				}
			}
			args, _ := raw.(map[string]any)
			if s, isStr := raw.(string); isStr && args == nil {
				_ = json.Unmarshal([]byte(s), &args) // stringified object → object
			}
			if args == nil {
				args = map[string]any{}
			}
			args, dropped := repairArgs(args, mt.InputSchema)
			out, err := cl.CallTool(ctx, name, args)
			if err == nil {
				examples.remember(name, args, mt.InputSchema)
			}
			return noteDropped(out, err, dropped)
		},
	})
}

// lazyExamples persists the calls that succeeded against a lazy server in the
// shared memory store and renders them into the server's listing. The key is
// stable per tool (the latest working arguments win), so the store stays
// bounded by the catalog size rather than by the number of runs.
type lazyExamples struct {
	srv string
	mem *memory.Store
}

const maxExampleArgs = 800 // a wordcraft batch of ~14 commands is ~600 bytes and is the example most worth keeping

func (e *lazyExamples) key(tool string) string { return "mcp:" + e.srv + ":" + tool }

// remember stores args as the tool's working example unless a required
// property is missing: a server may accept a degenerate call (wordcraft batch
// with no commands answers "[]") and that must not become the example.
func (e *lazyExamples) remember(tool string, args map[string]any, schema map[string]any) {
	if e.mem == nil {
		return
	}
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			if s, _ := r.(string); s != "" {
				if _, present := args[s]; !present {
					return
				}
			}
		}
	}
	b, err := json.Marshal(args)
	if err != nil || len(b) > maxExampleArgs {
		return // a working call too long to show compactly is not worth a listing line
	}
	_ = e.mem.Store(e.key(tool), string(b), []string{"mcp", e.srv})
}

// render returns the remembered calls: all of the server's when tool is "",
// else that tool's only. Empty when nothing is known.
func (e *lazyExamples) render(tool string) string {
	if e.mem == nil {
		return ""
	}
	entries, err := e.mem.List(e.srv)
	if err != nil {
		return ""
	}
	prefix := e.key("")
	var lines []string
	for _, en := range entries {
		if !strings.HasPrefix(en.Key, prefix) {
			continue
		}
		name := strings.TrimPrefix(en.Key, prefix)
		if tool != "" && name != tool {
			continue
		}
		lines = append(lines, name+" "+en.Value)
		if len(lines) == 20 {
			break
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "Calls that worked in earlier runs (name arguments):\n" + strings.Join(lines, "\n")
}

// lazyToolsListing renders the catalog or one tool's full schema, compactly: the
// point of lazy mode is to spend tokens only on demand. Each catalog line carries
// the tool's parameter names (required first, optional marked "?") so a worker
// can usually call a simple tool straight away instead of spending a second
// step on its schema.
func lazyToolsListing(srv string, catalog []tools.MCPTool, byName map[string]tools.MCPTool, name, filter string) (string, error) {
	if name != "" {
		name = strings.TrimPrefix(name, srv+"__")
		mt, ok := byName[name]
		if !ok {
			return "", fmt.Errorf("%s has no tool %q", srv, name)
		}
		schema, _ := json.Marshal(mt.InputSchema)
		return name + ": " + mt.Description + "\ninput_schema: " + string(schema), nil
	}
	var b strings.Builder
	b.WriteString("Call with " + sanitizeToolName(srv+"__call") + " {name, arguments}; params: required first, ? = optional; " +
		sanitizeToolName(srv+"__tools") + " {name} gives a full schema.\n")
	filter = strings.ToLower(strings.TrimSpace(filter))
	shown := 0
	for _, mt := range catalog {
		if filter != "" && !strings.Contains(strings.ToLower(mt.Name+" "+mt.Description), filter) {
			continue
		}
		shown++
		d := strings.SplitN(mt.Description, "\n", 2)[0]
		b.WriteString(mt.Name + "(" + schemaSignature(mt.InputSchema, 10) + ") — " + truncate(d, 120) + "\n")
	}
	if filter != "" {
		if shown == 0 {
			// An empty match is not worth a retry step: the worker's next move
			// is always "list without filter", so answer with that listing now.
			// (Observed: a wordcraft worker filtering for "bullet"/"replace" —
			// those are commands inside `execute`, not tools — three times.)
			full, err := lazyToolsListing(srv, catalog, byName, "", "")
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("No tool name or description matches %q; the server's %d tools are listed below. "+
				"What you want may be a sub-command of one of them (look for list_commands/execute/run_command/batch).\n%s",
				filter, len(catalog), full), nil
		}
		b.WriteString(fmt.Sprintf("(%d of %d tools match %q)\n", shown, len(catalog), filter))
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// schemaSignature lists a JSON-schema object's property names: required ones in
// the schema's own order, then optional ones alphabetically with "?", at most
// max names before "…".
func schemaSignature(schema map[string]any, max int) string {
	propsAny, _ := schema["properties"].(map[string]any)
	var names []string
	seen := map[string]bool{}
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			if s, _ := r.(string); s != "" && !seen[s] {
				if _, exists := propsAny[s]; exists || len(propsAny) == 0 {
					names = append(names, s)
					seen[s] = true
				}
			}
		}
	}
	var opt []string
	for k := range propsAny {
		if !seen[k] {
			opt = append(opt, k+"?")
		}
	}
	sort.Strings(opt)
	names = append(names, opt...)
	if len(names) > max {
		names = append(names[:max], "…")
	}
	return strings.Join(names, ", ")
}

func firstName(names []string) string {
	if len(names) == 0 {
		return "tool"
	}
	return names[0]
}

// repairArgs is the forwarding pipeline for one MCP call: unknown top-level keys
// are dropped first (strict servers), then the stringified/empty-value repair runs.
func repairArgs(a map[string]any, schema map[string]any) (map[string]any, []string) {
	a, dropped := dropUnknownArgs(a, schema)
	return coerceStringifiedArgs(a, schema), dropped
}

// dropUnknownArgs removes top-level argument keys the tool's schema does not
// declare, but only when the schema is closed (additionalProperties:false) and
// lists properties. The Craft servers answer such keys with -32602 and a weak
// worker then loops on the same call; dropping the stray key (usually a
// misspelt or invented option) lets the call through, and the dropped names are
// returned so the caller can tell the model. Open schemas pass untouched.
func dropUnknownArgs(a map[string]any, schema map[string]any) (map[string]any, []string) {
	if len(a) == 0 {
		return a, nil
	}
	if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
		return a, nil
	}
	propsAny, ok := schema["properties"].(map[string]any)
	if !ok || len(propsAny) == 0 {
		return a, nil
	}
	var dropped []string
	for k := range a {
		if _, known := propsAny[k]; !known {
			dropped = append(dropped, k)
		}
	}
	if len(dropped) == 0 {
		return a, nil
	}
	sort.Strings(dropped)
	out := make(map[string]any, len(a))
	for k, v := range a {
		if _, known := propsAny[k]; known {
			out[k] = v
		}
	}
	return out, dropped
}

// noteDropped tells the model which argument names were removed before the call,
// on success and on failure alike, so it stops sending them.
func noteDropped(out string, err error, dropped []string) (string, error) {
	if len(dropped) == 0 {
		return out, err
	}
	note := "note: ignored unknown argument(s) " + strings.Join(dropped, ", ") + " (not in the tool's schema; do not send them)"
	if err != nil {
		return out, fmt.Errorf("%w (%s)", err, note)
	}
	return out + "\n" + note, nil
}

// coerceStringifiedArgs repairs the cheapest-model habit of sending a nested
// object/array argument as a JSON STRING ("arguments": "{\"doc\":1}"). Servers
// validate against their schema and reject it ("arguments must be an object"),
// and a weak worker then loops on the identical failing call — observed with
// pdfcraft-cli's meta tool_call on deepseek-v4-flash. When the tool's schema
// declares a property as object/array and the value arrived as a string that
// parses to that shape, the parsed value is forwarded instead. Anything else is
// passed through untouched (never guess types the schema doesn't declare).
func coerceStringifiedArgs(a map[string]any, schema map[string]any) map[string]any {
	propsAny, ok := schema["properties"].(map[string]any)
	if !ok || len(a) == 0 {
		return a
	}
	required := map[string]bool{}
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			if s, _ := r.(string); s != "" {
				required[s] = true
			}
		}
	}
	var out map[string]any
	for key, val := range a {
		// Drop "nothing" values on OPTIONAL properties: null, "" and empty
		// containers. Some models populate every schema field (observed: a
		// worker sending name="" query="" to a search tool and spinning on
		// "unknown tool \"\""). Only emission noise is removed — false and 0
		// are legitimate explicit values and are kept, and required
		// properties are always forwarded so the server reports them.
		if !required[key] && isEmptyArg(val) {
			if out == nil {
				out = make(map[string]any, len(a))
				for k, v := range a {
					out[k] = v
				}
			}
			delete(out, key)
			continue
		}
		s, isStr := val.(string)
		if !isStr {
			continue
		}
		prop, _ := propsAny[key].(map[string]any)
		if !schemaWants(prop, "object") && !schemaWants(prop, "array") {
			continue
		}
		var parsed any
		if json.Unmarshal([]byte(s), &parsed) != nil {
			continue
		}
		switch parsed.(type) {
		case map[string]any:
			if !schemaWants(prop, "object") {
				continue
			}
		case []any:
			if !schemaWants(prop, "array") {
				continue
			}
		default:
			continue
		}
		if out == nil {
			out = make(map[string]any, len(a))
			for k, v := range a {
				out[k] = v
			}
		}
		out[key] = parsed
	}
	if out == nil {
		return a
	}
	return out
}

// isEmptyArg reports a null, empty-string or empty-container value — never
// false or 0, which are explicit choices.
func isEmptyArg(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}
	return false
}

// schemaWants reports whether a JSON-schema property accepts the given type
// (either as "type": "object" or within a "type": [...] list).
func schemaWants(prop map[string]any, typ string) bool {
	switch t := prop["type"].(type) {
	case string:
		return t == typ
	case []any:
		for _, x := range t {
			if s, _ := x.(string); s == typ {
				return true
			}
		}
	}
	return false
}
