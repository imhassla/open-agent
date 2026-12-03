package agent

import (
	"os"
	"regexp"
	"strconv"
	"strings"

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

func capDetail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "\n…[truncated]"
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
	seen := map[string]bool{}
	for _, p := range paths {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		fi, err := os.Stat(p)
		switch {
		case err != nil:
			snaps = append(snaps, fileSnap{path: p})
		case fi.Mode().IsRegular() && fi.Size() <= maxSnapshotFile:
			if b, rerr := os.ReadFile(p); rerr == nil {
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
