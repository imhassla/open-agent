package agent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/imhassla/open-agent/internal/llm"
)

// DeepSeek models sometimes write their native tool-call markup (DSML) into
// the message text instead of returning structured tool_calls:
//
//	<｜DSML｜function_calls>
//	<｜DSML｜invoke name="final_answer">
//	<｜DSML｜parameter name="answer" string="true">…</｜DSML｜parameter>
//	</｜DSML｜invoke>
//	</｜DSML｜function_calls>
//
// Seen in a research run with tokens missing ("<｜DSML｜ calls>", no opening
// parameter tag): the whole report was a final_answer argument, and the
// markup became the answer. dsmlCalls turns such text back into tool calls.
const dsmlMark = "｜DSML｜"

var (
	dsmlInvokeRe = regexp.MustCompile(`<` + dsmlMark + `\s*invoke\s+name="([^"]+)"\s*>`)
	dsmlParamRe  = regexp.MustCompile(`(?s)<` + dsmlMark + `\s*parameter\s+name="([^"]+)"([^>]*)>(.*?)</` + dsmlMark + `\s*parameter\s*>`)
	dsmlCloseRe  = regexp.MustCompile(`</` + dsmlMark + `\s*parameter\s*>`)
	dsmlTagRe    = regexp.MustCompile(`</?` + dsmlMark + `[^>]*>`)
)

// dsmlCalls parses DSML tool calls out of content. It returns the text before
// the markup and the calls, or ok=false when content holds no invoke the
// parser can read. soleParam names a tool's only required parameter (""
// when it has none or several): a call whose parameter tags were lost puts
// its whole body there.
func dsmlCalls(content string, soleParam func(tool string) string) (text string, calls []llm.ToolCall, ok bool) {
	start := strings.Index(content, "<"+dsmlMark)
	if start < 0 {
		return content, nil, false
	}
	invokes := dsmlInvokeRe.FindAllStringSubmatchIndex(content, -1)
	for i, m := range invokes {
		name := content[m[2]:m[3]]
		end := len(content)
		if i+1 < len(invokes) {
			end = invokes[i+1][0]
		}
		body := content[m[1]:end]
		if j := strings.Index(body, "</"+dsmlMark+" invoke"); j >= 0 {
			body = body[:j]
		} else if j := strings.Index(body, "</"+dsmlMark+"invoke"); j >= 0 {
			body = body[:j]
		}
		args := map[string]any{}
		for _, p := range dsmlParamRe.FindAllStringSubmatch(body, -1) {
			args[p[1]] = dsmlValue(p[3], p[2])
		}
		if len(args) == 0 {
			p := soleParam(name)
			if p == "" {
				continue
			}
			v := body
			if loc := dsmlCloseRe.FindStringIndex(v); loc != nil {
				v = v[:loc[0]]
			}
			v = strings.TrimSpace(dsmlTagRe.ReplaceAllString(v, ""))
			if v == "" {
				continue
			}
			args[p] = v
		}
		raw, err := json.Marshal(args)
		if err != nil {
			continue
		}
		tc := llm.ToolCall{ID: fmt.Sprintf("dsml_%d", i+1), Type: "function"}
		tc.Function.Name, tc.Function.Arguments = name, string(raw)
		calls = append(calls, tc)
	}
	if len(calls) == 0 {
		return content, nil, false
	}
	return strings.TrimSpace(content[:start]), calls, true
}

// dsmlValue decodes a parameter: string="true" (or no attribute) is the raw
// text, otherwise the text is JSON when it parses.
func dsmlValue(v, attrs string) any {
	if strings.Contains(attrs, `string="false"`) {
		var x any
		if json.Unmarshal([]byte(strings.TrimSpace(v)), &x) == nil {
			return x
		}
	}
	return strings.TrimSpace(v)
}

// soleRequiredParam returns the name of tool's only required parameter in
// r, or "" when it has none, several, or r does not know the tool.
// final_answer's is "answer".
func (r *Registry) soleRequiredParam(tool string) string {
	if tool == "final_answer" {
		return "answer" // the loop intercepts it whatever the registry holds
	}
	t, ok := r.Get(tool)
	if !ok {
		return ""
	}
	var names []string
	switch req := t.Def.Function.Parameters["required"].(type) {
	case []string:
		names = req
	case []any:
		for _, x := range req {
			if s, ok := x.(string); ok {
				names = append(names, s)
			}
		}
	}
	if len(names) != 1 {
		return ""
	}
	return names[0]
}
