package agent

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/tools"
)

// Caps on the tool detail carried by events (and so written to events.jsonl):
// enough to expand any realistic cell, bounded so a runaway output can't bloat
// a trace.
const (
	maxDetailArgs   = 16 << 10
	maxDetailOutput = 64 << 10
	maxSnapshotFile = 2 << 20 // files larger than this are not diffed for display
)

// capDetail cuts s to about n bytes on a line boundary (never mid-rune), so a
// capped diff stays parseable and a capped output stays valid UTF-8.
func capDetail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := s[:n]
	if i := strings.LastIndexByte(cut, '\n'); i > n/2 {
		cut = cut[:i]
	} else {
		for len(cut) > 0 && !utf8.ValidString(cut) {
			cut = cut[:len(cut)-1]
		}
	}
	return cut + "\n~"
}

var exitStatusRe = regexp.MustCompile(`^exit error: exit status (\d+)`)

// commandExit extracts a shell command's non-zero exit status from the bash
// tool's result ("exit error: exit status N\n--- output ---\n…").
func commandExit(output string) (int, bool) {
	m := exitStatusRe.FindStringSubmatch(output)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// fileSnap is one file's content before a mutating call.
type fileSnap struct {
	path    string
	before  string
	existed bool
}

// snapshotEditTargets reads the files a mutating tool call names (path-like
// args, and every apply_patch edit's path) so the change can be diffed for
// display afterwards. Non-mutating tools, unreadable or huge files: nothing.
func (a *Agent) snapshotEditTargets(tc llm.ToolCall) []fileSnap {
	t, ok := a.Registry.Get(tc.Function.Name)
	if !ok || !t.Applies {
		return nil
	}
	args := toolArgs(tc)
	var paths []string
	if p := argPath(args, "path", "file", "filename", "filepath"); p != "" {
		paths = append(paths, p)
	}
	if edits, err := parsePatchEdits(args); err == nil {
		for _, e := range edits {
			paths = append(paths, e.Path)
		}
	}
	var snaps []fileSnap
	var captured []os.FileInfo
	seen := map[string]bool{}
	for _, p := range paths {
		if p == "" {
			continue
		}
		p = filepath.Clean(p) // "./x" and "x" are one file (planPatch cleans too)
		if seen[p] {
			continue
		}
		seen[p] = true
		fi, err := os.Stat(p)
		switch {
		case err != nil:
			snaps = append(snaps, fileSnap{path: p})
		case fi.Mode().IsRegular() && fi.Size() <= maxSnapshotFile:
			// Match patch planning: report one diff per underlying file.
			if slices.ContainsFunc(captured, func(prev os.FileInfo) bool { return os.SameFile(fi, prev) }) {
				continue
			}
			if b, rerr := os.ReadFile(p); rerr == nil {
				captured = append(captured, fi)
				snaps = append(snaps, fileSnap{path: p, before: string(b), existed: true})
			}
		}
	}
	return snaps
}

// diffSnapshots diffs each snapshotted file against its current content into
// the ToolDetail.Diff format ("F path" then NumberedDiff lines per changed file).
func diffSnapshots(snaps []fileSnap) (diff string, added, removed int, newFile bool) {
	var sb strings.Builder
	allNew := true
	for _, s := range snaps {
		b, err := os.ReadFile(s.path)
		if err != nil || len(b) > maxSnapshotFile {
			continue
		}
		after := string(b)
		if s.existed && after == s.before {
			continue
		}
		if isBinary(s.before) || isBinary(after) {
			sb.WriteString("F " + s.path + "\n!binary\n")
			allNew = allNew && !s.existed
			continue
		}
		body, add, rem := tools.NumberedDiff(s.before, after)
		sb.WriteString("F " + s.path + "\n" + body)
		added += add
		removed += rem
		allNew = allNew && !s.existed
	}
	if sb.Len() == 0 {
		return "", 0, 0, false
	}
	return capDetail(sb.String(), maxDetailOutput), added, removed, allNew
}

// isBinary: a NUL byte in the first 8 KB (git's heuristic).
func isBinary(s string) bool {
	return strings.IndexByte(s[:min(len(s), 8<<10)], 0) >= 0
}
