package agent

import (
	"context"
	"encoding/json"
	"regexp"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/tools"
)

var reToolUnsafe = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// sanitizeToolName makes a namespaced MCP tool name safe for providers that
// restrict function-name charset/length (commonly [a-zA-Z0-9_-], <=64 chars). The
// handler still dispatches by the ORIGINAL MCP tool name, so this only affects the
// name advertised to the model.
func sanitizeToolName(s string) string {
	s = reToolUnsafe.ReplaceAllString(s, "_")
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

// RegisterMCP registers every tool advertised by the given MCP clients into the
// registry, namespaced as "<server>__<tool>" (sanitized) to avoid colliding with
// builtins. Each handler forwards the call over the live MCP connection.
func RegisterMCP(r *Registry, clients []*tools.MCPClient) {
	for _, cl := range clients {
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
				Handler: func(ctx context.Context, a map[string]any) (string, error) {
					return cl.CallTool(ctx, mt.Name, coerceStringifiedArgs(a, params))
				},
			})
		}
	}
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
