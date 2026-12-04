package ui

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/imhassla/open-agent/internal/event"
)

// Preview sizes (collapsed cells). Failures show the tail — that is where a
// compiler or test error lives; successes show the head.
const (
	previewHead    = 3
	previewTail    = 4
	previewDiff    = 8
	previewGeneric = 2
	previewPlan    = 12
)

// call is a tool call between its start and end events.
type call struct {
	id, name, task string
	args           map[string]any
	rawArgs        string
	start          time.Time
	tail           string // last complete line of live output (status line)
	partial        string // live output after the last newline
}

// exploreTools are read-only lookups batched into one "Explored" cell.
var exploreTools = map[string]bool{
	"read_file": true, "glob": true, "grep": true, "repo_map": true,
	"go_symbols": true, "go_find_refs": true, "lsp_diagnostics": true,
	"web_search": true, "web_fetch": true, "memory_recall": true, "semantic_recall": true,
}

// hiddenTools never get a cell (final_answer's text is the answer itself).
var hiddenTools = map[string]bool{"final_answer": true}

func argString(args map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := args[k]; ok {
			switch t := v.(type) {
			case string:
				if t != "" {
					return t
				}
			case float64, bool:
				return fmt.Sprint(t)
			}
		}
	}
	return ""
}

// parseArgs decodes a call's arguments with every string sanitized: they come
// from the model (steerable by injected content) and end up in cell headers,
// the status line and expansions.
func parseArgs(raw string) map[string]any {
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) != nil || m == nil {
		return map[string]any{}
	}
	return cleanValue(m).(map[string]any)
}

func cleanValue(v any) any {
	switch t := v.(type) {
	case string:
		return clean(t)
	case map[string]any:
		for k, x := range t {
			t[k] = cleanValue(x)
		}
	case []any:
		for i, x := range t {
			t[i] = cleanValue(x)
		}
	}
	return v
}

// cellOut is a rendered cell: the collapsed preview lines, the full expansion,
// and whether the preview hides anything (→ show the "#id" hint).
type cellOut struct {
	preview   []string
	full      string
	truncated bool
}

// body prefixes preview body lines with the tree connector.
func body(st style, ls []string) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		if i == 0 {
			out[i] = st.dim("  └ ") + l
		} else {
			out[i] = "    " + l
		}
	}
	return out
}

func fmtDur(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", ms)
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	default:
		return fmtElapsed(d)
	}
}

// fmtElapsed renders a duration as 0s, 42s, 1m 05s, 1h 02m 03s.
func fmtElapsed(d time.Duration) string {
	s := int(d.Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm %02ds", s/60, s%60)
	default:
		return fmt.Sprintf("%dh %02dm %02ds", s/3600, s%3600/60, s%60)
	}
}

// commandOutput strips the bash tool's failure wrapper.
func commandOutput(out string) string {
	if i := strings.Index(out, "\n--- output ---\n"); i >= 0 && strings.HasPrefix(out, "exit error:") {
		return out[i+len("\n--- output ---\n"):]
	}
	if out == "(command produced no output)" {
		return ""
	}
	return out
}

// renderRan is the cell of a shell command.
func renderRan(st style, c *call, d *event.ToolDetail, width int, verbose bool) cellOut {
	cmdLines := lines(argString(c.args, "command", "cmd"))
	cmd := ""
	if len(cmdLines) > 0 {
		cmd = cmdLines[0]
		if len(cmdLines) > 1 {
			cmd += fmt.Sprintf(" … (+%d lines)", len(cmdLines)-1)
		}
	}
	bullet, meta := st.green("•"), ""
	if d.DurMS >= 1000 {
		meta = st.dim(" · " + fmtDur(d.DurMS))
	}
	out := commandOutput(d.Output)
	why := ""
	if d.Err {
		bullet = st.red("•")
		why = "failed"
		switch {
		case d.Exit != 0:
			why = fmt.Sprintf("exit %d", d.Exit)
		case strings.Contains(d.Output, "timed out"):
			why = "timed out"
		case strings.HasPrefix(d.Output, "exit error: signal: "):
			why = clip(clean(strings.SplitN(strings.TrimPrefix(d.Output, "exit error: signal: "), "\n", 2)[0]), 24)
		}
		meta = st.red(" ✗ "+why) + meta
		if strings.HasPrefix(out, "ERROR: ") {
			out = strings.TrimPrefix(out, "ERROR: ")
		}
	}
	head := bullet + " " + st.bold("Ran") + " " + clip(cmd, width-10)
	ls := lines(out)
	full := "$ " + strings.Join(cmdLines, "\n  ") + "\n" + strings.Join(ls, "\n")
	if len(ls) == 0 {
		full += "(no output)"
	}
	status := "✓"
	if d.Err {
		status = "✗ " + why
	}
	full = strings.TrimRight(full, "\n") + "\n" + status + " · " + fmtDur(d.DurMS)
	o := cellOut{full: clean(full)}
	var shown []string
	switch {
	case len(ls) == 0:
		shown = []string{st.dim("(no output)")}
	case verbose:
		shown = ls
	case d.Err && len(ls) > previewTail+1:
		shown = append([]string{st.dim(fmt.Sprintf("… +%d lines", len(ls)-previewTail))}, ls[len(ls)-previewTail:]...)
		o.truncated = true
	case !d.Err && len(ls) > previewHead+1:
		shown = append(append([]string{}, ls[:previewHead]...), st.dim(fmt.Sprintf("… +%d lines", len(ls)-previewHead)))
		o.truncated = true
	default:
		shown = ls
	}
	for i, l := range shown {
		if !strings.HasPrefix(l, "\x1b") && !strings.HasPrefix(l, "… +") {
			shown[i] = st.dim(clip(l, width-4))
		}
	}
	o.preview = append([]string{head + meta}, body(st, shown)...)
	return o
}

// fileDiff is one file's section of a ToolDetail.Diff.
type fileDiff struct {
	path     string
	lines    []string
	add, rem int
	binary   bool
}

func parseDiff(diff string) []fileDiff {
	var files []fileDiff
	for _, l := range strings.Split(strings.TrimRight(diff, "\n"), "\n") {
		if strings.HasPrefix(l, "F ") {
			files = append(files, fileDiff{path: clean(l[2:])})
			continue
		}
		if len(files) == 0 || l == "" {
			continue
		}
		f := &files[len(files)-1]
		if l == "!binary" {
			f.binary = true
			continue
		}
		if l[0] != '+' && l[0] != '-' && l[0] != ' ' && l != "~" {
			continue // a truncation marker or anything unexpected
		}
		f.lines = append(f.lines, l)
		switch l[0] {
		case '+':
			f.add++
		case '-':
			f.rem++
		}
	}
	return files
}

func counts(st style, add, rem int) string {
	if add < 0 {
		return st.dim("(binary)")
	}
	parts := []string{}
	if add > 0 || rem == 0 {
		parts = append(parts, st.green(fmt.Sprintf("+%d", add)))
	}
	if rem > 0 {
		parts = append(parts, st.red(fmt.Sprintf("-%d", rem)))
	}
	return "(" + strings.Join(parts, " ") + ")"
}

// diffLine renders one NumberedDiff entry: right-aligned line number, sign,
// text — colored by kind.
func diffLine(st style, l string, numW, width int) string {
	if l == "~" {
		return st.dim(strings.Repeat(" ", numW) + " ⋮")
	}
	op := l[0]
	num, text, _ := strings.Cut(l[1:], " ")
	s := fmt.Sprintf("%*s %c%s", numW, num, op, text)
	s = clip(clean(s), width-4)
	switch op {
	case '+':
		return st.green(s)
	case '-':
		return st.red(s)
	}
	return st.dim(s)
}

// renderEdited is the cell of a file-mutating call.
func renderEdited(st style, c *call, d *event.ToolDetail, width int, verbose bool) cellOut {
	files := parseDiff(d.Diff)
	path := argString(c.args, "path", "file", "filename", "filepath")
	if d.Err || len(files) == 0 {
		msg := lines(strings.TrimPrefix(d.Output, "ERROR: "))
		if !d.Err {
			// Nothing changed on disk: the user rejected the edit at the diff gate,
			// or the call was a no-op (go_fmt on a formatted file).
			if strings.Contains(d.Output, "REJECTED this edit") {
				head := st.red("•") + " " + st.bold("Edit rejected") + " " + clip(path, width-18) + st.dim(" (not written)")
				return cellOut{preview: []string{head}, full: clean(d.Output)}
			}
			head := st.green("•") + " " + st.bold("Unchanged") + " " + clip(path, width-14)
			return cellOut{preview: []string{head}, full: clean(d.Output)}
		}
		head := st.red("•") + " " + st.bold("Edit failed") + " " + clip(path, width-16)
		shown := msg
		if len(shown) > 2 && !verbose {
			shown = shown[:2]
		}
		for i := range shown {
			shown[i] = st.dim(clip(shown[i], width-4))
		}
		return cellOut{preview: append([]string{head}, body(st, shown)...), full: clean(d.Output), truncated: len(msg) > len(shown)}
	}
	numW := 1
	for _, f := range files {
		for _, l := range f.lines {
			if n, _, _ := strings.Cut(l[1:], " "); len(n) > numW && l != "~" {
				numW = len(n)
			}
		}
	}
	verb := "Edited"
	if d.NewFile {
		verb = "Added"
	}
	var out cellOut
	var head string
	if len(files) == 1 {
		add := d.Added
		if files[0].binary {
			add = -1
		}
		head = st.green("•") + " " + st.bold(verb) + " " + clip(files[0].path, width-20) + " " + counts(st, add, d.Removed)
	} else {
		head = st.green("•") + " " + st.bold(verb) + fmt.Sprintf(" %d files ", len(files)) + counts(st, d.Added, d.Removed)
	}
	var full strings.Builder
	var shown []string
	budget := previewDiff
	for i, f := range files {
		fa := f.add
		if f.binary {
			fa = -1
		}
		fmt.Fprintf(&full, "%s %s\n", f.path, counts(style{}, fa, f.rem))
		if len(files) > 1 {
			if i > 0 {
				shown = append(shown, "")
			}
			shown = append(shown, clip(f.path, width-16)+" "+counts(st, fa, f.rem))
		}
		hidden := 0
		for _, l := range f.lines {
			full.WriteString(diffLine(style{}, l, numW, 1<<20) + "\n")
			if l == "~" || l[0] == ' ' {
				if verbose {
					shown = append(shown, diffLine(st, l, numW, width))
				}
				continue
			}
			if verbose || budget > 0 {
				shown = append(shown, diffLine(st, l, numW, width))
				budget--
			} else {
				hidden++
			}
		}
		if hidden > 0 {
			shown = append(shown, st.dim(fmt.Sprintf("… +%d lines", hidden)))
			out.truncated = true
		}
	}
	out.preview = append([]string{head}, body(st, shown)...)
	out.full = strings.TrimRight(full.String(), "\n")
	return out
}

// exploreItem is one read-only lookup inside an Explored cell.
type exploreItem struct {
	verb, what string
	err        bool
	full       string
}

func describeExplore(c *call, d *event.ToolDetail) exploreItem {
	a := c.args
	it := exploreItem{err: d.Err}
	switch c.name {
	case "read_file":
		it.verb, it.what = "Read", argString(a, "path", "file", "filename", "filepath")
		if s, e := argString(a, "start_line", "offset"), argString(a, "end_line", "limit"); s != "" || e != "" {
			it.what += ":" + s + "-" + e
		}
	case "glob":
		it.verb, it.what = "List", argString(a, "pattern", "path")
	case "grep":
		it.verb, it.what = "Search", argString(a, "pattern", "query")
		if p := argString(a, "path", "glob"); p != "" {
			it.what += " in " + p
		}
	case "repo_map":
		it.verb, it.what = "Map", argString(a, "path")
	case "go_symbols":
		it.verb, it.what = "Symbols", argString(a, "path")
	case "go_find_refs":
		it.verb, it.what = "Refs", argString(a, "name")
	case "lsp_diagnostics":
		it.verb, it.what = "Diagnose", argString(a, "path")
	case "web_search":
		it.verb, it.what = "Web", argString(a, "query", "q")
	case "web_fetch":
		it.verb, it.what = "Fetch", argString(a, "url")
	default:
		it.verb, it.what = "Recall", argString(a, "query", "key")
	}
	if it.what == "" {
		it.what = "."
	}
	it.full = fmt.Sprintf("%s %s\n%s", it.verb, it.what, strings.TrimRight(clean(d.Output), "\n"))
	return it
}

// renderExplored merges a run of lookups: consecutive successful reads share a
// line ("Read a.go, b.go"), failures are marked.
func renderExplored(st style, items []exploreItem, width int, verbose bool) cellOut {
	var rows []string
	errs := 0
	for i := 0; i < len(items); i++ {
		it := items[i]
		row := st.accent(it.verb) + " " + it.what
		if it.verb == "Read" && !it.err {
			names := []string{it.what}
			for i+1 < len(items) && items[i+1].verb == "Read" && !items[i+1].err {
				i++
				names = append(names, items[i].what)
			}
			row = st.accent("Read") + " " + strings.Join(names, ", ")
		}
		if it.err {
			errs++
			row += st.red(" ✗")
		}
		rows = append(rows, clipStyled(row, width-4))
	}
	head := st.green("•") + " " + st.bold("Explored")
	if errs > 0 {
		head += st.dim(fmt.Sprintf(" · %d %s", errs, plural(errs, "error", "errors")))
	}
	var full []string
	for _, it := range items {
		full = append(full, it.full)
	}
	o := cellOut{full: strings.Join(full, "\n\n"), truncated: !verbose}
	o.preview = append([]string{head}, body(st, rows)...)
	return o
}

// clipStyled clips a row that may contain ANSI codes by its visible text.
func clipStyled(s string, n int) string {
	plain := ansiRe.ReplaceAllString(s, "")
	if displayWidth(plain) <= n {
		return s
	}
	return clip(plain, n)
}

type planItem struct {
	text  string
	state byte // 'd' done, 'a' in progress, 'p' pending
}

// planItems reads a todo_write's items.
func planItems(c *call) []planItem {
	raw, _ := c.args["todos"].([]any)
	if raw == nil {
		if s, ok := c.args["todos"].(string); ok {
			_ = json.Unmarshal([]byte(s), &raw)
		}
	}
	var items []planItem
	for _, x := range raw {
		m, _ := x.(map[string]any)
		text := clean(strings.TrimSpace(argString(m, "content", "task", "title")))
		if text == "" {
			continue
		}
		switch strings.ToLower(argString(m, "status")) {
		case "done", "completed", "complete":
			items = append(items, planItem{text, 'd'})
		case "in_progress", "in-progress", "doing", "active":
			items = append(items, planItem{text, 'a'})
		default:
			items = append(items, planItem{text, 'p'})
		}
	}
	return items
}

func (st style) planRow(it planItem, width int) string {
	switch it.state {
	case 'd':
		return st.dim("✔ ") + st.strike(clip(it.text, width-6))
	case 'a':
		return st.accent("▸ " + clip(it.text, width-6))
	}
	return st.dim("□ " + clip(it.text, width-6))
}

// pinnedPlan is the plan kept in the live pane: a header and at most
// maxItems items around the first unfinished one.
func pinnedPlan(st style, items []planItem, width, maxItems int) []string {
	done, first := 0, -1
	for i, it := range items {
		if it.state == 'd' {
			done++
		} else if first < 0 {
			first = i
		}
	}
	if len(items) == 0 {
		return nil
	}
	if first < 0 {
		first = len(items) - 1
	}
	from := max(0, min(first-1, len(items)-maxItems))
	to := min(len(items), from+maxItems)
	rows := []string{st.accent("•") + " " + st.bold("Plan") + st.dim(fmt.Sprintf(" · %d/%d done", done, len(items)))}
	if from > 0 {
		rows = append(rows, st.dim(fmt.Sprintf("  … %d done above", from)))
	}
	for _, it := range items[from:to] {
		rows = append(rows, "  "+st.planRow(it, width-2))
	}
	if to < len(items) {
		rows = append(rows, st.dim(fmt.Sprintf("  … +%d more", len(items)-to)))
	}
	return rows
}

// renderPlan is the cell of a todo_write: ✔ done, ▸ in progress, □ pending.
func renderPlan(st style, c *call, width int) cellOut {
	done := 0
	var rows, full []string
	for _, it := range planItems(c) {
		rows = append(rows, st.planRow(it, width))
		switch it.state {
		case 'd':
			done++
			full = append(full, "✔ "+it.text)
		case 'a':
			full = append(full, "▸ "+it.text)
		default:
			full = append(full, "□ "+it.text)
		}
	}
	total := len(full)
	if len(rows) > previewPlan {
		rows = append(rows[:previewPlan], st.dim(fmt.Sprintf("… +%d items", total-previewPlan)))
	}
	head := st.accent("•") + " " + st.bold("Plan") + st.dim(fmt.Sprintf(" · %d/%d done", done, total))
	return cellOut{preview: append([]string{head}, body(st, rows)...), full: strings.Join(full, "\n")}
}

// renderGeneric covers every other tool (MCP servers, memory, consensus…).
func renderGeneric(st style, c *call, d *event.ToolDetail, digest string, width int, verbose bool) cellOut {
	name := clean(c.name)
	if s, ok := c.args["name"].(string); ok && strings.HasSuffix(name, "call") {
		name = strings.TrimSuffix(strings.TrimSuffix(name, "call"), "_") + "." + s // pdfcraft__call(name=x) → pdfcraft.x
	}
	bullet := st.green("•")
	if d.Err {
		bullet = st.red("•")
	}
	head := bullet + " " + st.bold("Called") + " " + clip(name, width/2)
	if digest != "" {
		head += st.dim(" " + clip(digest, width-displayWidth(name)-12))
	}
	ls := lines(strings.TrimPrefix(d.Output, "ERROR: "))
	o := cellOut{full: clean(c.name + " " + c.rawArgs + "\n" + d.Output)}
	shown := ls
	if !verbose && len(ls) > previewGeneric+1 {
		shown = append(append([]string{}, ls[:previewGeneric]...), fmt.Sprintf("… +%d lines", len(ls)-previewGeneric))
		o.truncated = true
	}
	for i := range shown {
		shown[i] = st.dim(clip(shown[i], width-4))
	}
	o.preview = append([]string{head}, body(st, shown)...)
	return o
}
