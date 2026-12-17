package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// PatchEdit is one search/replace block of an apply_patch call: replace the
// unique occurrence of Search in Path with Replace. Search/replace blocks (not
// line-numbered unified-diff hunks) are deliberate: cheap workers copy literal
// text reliably but mangle @@ line numbers, and the format reuses the exact
// unique-match mental model edit_file already drills.
type PatchEdit struct {
	Path    string
	Search  string
	Replace string
}

// planPatch validates every edit and computes each touched file's final content
// WITHOUT writing — the single source of truth for ApplyPatch (write) and
// ApplyPatchPreview (diff gate), like editPlan is for EditFile. Edits apply in
// order; several blocks may target the same file (each block matches against
// the content as left by the previous blocks). Error wording mirrors editPlan's
// ("not found" / "occurs N times") so the fault profile classifies both tools'
// misses identically.
func planPatch(edits []PatchEdit) (order []string, before, after map[string]string, err error) {
	order, before, after, _, err = planPatchSkipping(edits)
	return order, before, after, err
}

// planPatchSkipping is planPatch that also reports the 1-based numbers of the
// blocks it skipped. A block whose search equals its replace changes nothing:
// cheap models repeat an already-made change inside a new batch, and rejecting
// the whole batch for it cost round-trips (one run resent the same batch three
// times). It is skipped and reported; a batch of ONLY such blocks is still an
// error.
func planPatchSkipping(edits []PatchEdit) (order []string, before, after map[string]string, skipped []int, err error) {
	if len(edits) == 0 {
		return nil, nil, nil, nil, fmt.Errorf("apply_patch needs at least one edit")
	}
	real, longest := 0, 0
	for _, e := range edits {
		if e.Search == "" || e.Search != e.Replace {
			real++
			longest = max(longest, len(e.Search))
		}
	}
	if real == 0 {
		return nil, nil, nil, nil, fmt.Errorf("every edit has identical search and replace, so nothing would change (nothing was written)")
	}
	before = map[string]string{}
	after = map[string]string{}
	files := make(map[string]os.FileInfo)
	// An exact search can be created and consumed entirely within a
	// batch. Remember it even if the original disk text never had it.
	consumed := make(map[string][]string)
	for i, e := range edits {
		if e.Path == "" {
			return nil, nil, nil, nil, fmt.Errorf("edit %d: path must not be empty (nothing was written)", i+1)
		}
		// Normalize BEFORE keying: cheap models mix "./x" and "x" (or "a//b") for
		// the same file in one batch; unnormalized, those become two independent
		// entries each planned against original disk content, and the write loop's
		// last-write-wins silently drops the other edit while reporting success.
		e.Path = filepath.Clean(e.Path)
		if cerr := ConfineWrite(e.Path); cerr != nil {
			return nil, nil, nil, nil, fmt.Errorf("edit %d: %w (nothing was written)", i+1, cerr)
		}
		if e.Search == "" {
			return nil, nil, nil, nil, fmt.Errorf("edit %d: search must not be empty (nothing was written)", i+1)
		}
		// Clean cannot unify relative and absolute paths, symlinks or hard
		// links. Keep the first spelling for preview and write, and chain all
		// blocks targeting that same file after checking each supplied path.
		var rerr error
		if _, known := after[e.Path]; !known && len(edits) > 1 {
			var info os.FileInfo
			info, rerr = os.Stat(e.Path)
			if rerr == nil {
				for path, previous := range files {
					if os.SameFile(info, previous) {
						e.Path = path
						break
					}
				}
				files[e.Path] = info
			}
		}
		cur, seen := after[e.Path]
		if !seen {
			var data []byte
			if rerr == nil {
				data, rerr = readRegularFile(e.Path)
			}
			if rerr != nil {
				// Same recovery posture as editPlan: suggest near-matches but never
				// silently patch a different file than the one named.
				if os.IsNotExist(rerr) {
					if hint := notFoundHint(e.Path, resolveNear(e.Path)); hint != "" {
						return nil, nil, nil, nil, fmt.Errorf("edit %d: %s (pass the correct path explicitly; nothing was written)", i+1, hint)
					}
				}
				return nil, nil, nil, nil, fmt.Errorf("edit %d: %w (nothing was written)", i+1, rerr)
			}
			cur = string(data)
			before[e.Path] = cur
			// A skipped first block must still mark the path seen and
			// preserve its contents if no later block changes this file.
			after[e.Path] = cur
			order = append(order, e.Path)
		}
		if e.Search == e.Replace {
			// Unchanged block: skip it — but only when its text really is in
			// the file, so a wrong copy is not reported as "nothing to change".
			if strings.Contains(cur, e.Search) {
				skipped = append(skipped, i+1)
				continue
			}
			return nil, nil, nil, nil, fmt.Errorf("edit %d: %w (nothing was written)", i+1, missError("search text", e.Path, closestLineHint(cur, strings.Split(e.Search, "\n"))))
		}
		switch n, ambiguity := editMatches(cur, e.Search); {
		case n == 0:
			// A previous block consumed an exact match. Loose recovery
			// here could silently retarget the edit to another line.
			removed := slices.ContainsFunc(consumed[e.Path], func(text string) bool {
				return strings.Contains(text, e.Search)
			})
			if removed || (cur != before[e.Path] && strings.Contains(before[e.Path], e.Search)) {
				if path := filepath.Clean(edits[i].Path); path != e.Path {
					return nil, nil, nil, nil, fmt.Errorf("edit %d: %s and %s are the same file. An earlier edit changed this text. Keep both edits in one batch and search only for the distinct fragment each changes, or match the second search against the first replacement (nothing was written)", i+1, path, e.Path)
				}
				return nil, nil, nil, nil, fmt.Errorf("edit %d: search text not found in %s as an earlier edit of this same batch leaves it: "+
					"merge the overlapping blocks into one, or write this search against the text as the earlier block leaves it (nothing was written)", i+1, e.Path)
			}
			out, _, ok, hint := looseReplace(cur, e.Search, e.Replace)
			if !ok {
				return nil, nil, nil, nil, fmt.Errorf("edit %d: %w (nothing was written)", i+1, missError("search text", e.Path, hint))
			}
			if out == cur {
				return nil, nil, nil, nil, fmt.Errorf("edit %d: search and replace differ only in whitespace %s does not have, so nothing would change (nothing was written)", i+1, e.Path)
			}
			after[e.Path] = out
		case ambiguity != "":
			return nil, nil, nil, nil, fmt.Errorf("edit %d: search text occurs %s in %s; add surrounding context to make it unique (nothing was written)", i+1, ambiguity, e.Path)
		default:
			after[e.Path] = strings.Replace(cur, e.Search, e.Replace, 1)
		}
		if i+1 < len(edits) && cur != before[e.Path] {
			window := consumedWindow(cur, after[e.Path], longest-1)
			consumed[e.Path] = append(consumed[e.Path], window)
		}
	}
	// Only changed files belong in the approval label, write set, summary
	// and syntax checks. A skipped block or a chain that cancels itself
	// must not surface pre-existing errors as regressions from this patch.
	order = slices.DeleteFunc(order, func(p string) bool { return before[p] == after[p] })
	return order, before, after, skipped, nil
}

// PatchUnchanged identifies a validated batch with no net change.
const PatchUnchanged = "edits cancel each other out (nothing was written)"

// ApplyPatch applies a batch of search/replace edits ALL-OR-NOTHING: every
// block is validated (and the final contents computed) before any file is
// written, so a failing block can never leave the tree half-patched. Touched
// .go files are parse-checked afterward and findings are folded into the result
// (the same advisory the post-edit verify hook would add — apply_patch
// self-validates like go_replace_func, so the hook skips it).
func ApplyPatch(edits []PatchEdit) (string, error) {
	order, before, after, skipped, err := planPatchSkipping(edits)
	if err != nil {
		return "", err
	}
	if len(order) == 0 {
		return PatchUnchanged, nil
	}
	for _, p := range order {
		if err := writeRegularFile(p, []byte(after[p])); err != nil {
			return "", fmt.Errorf("writing %s: %w (earlier files in this patch WERE written — re-read them before retrying)", p, err)
		}
	}
	summary := fmt.Sprintf("%d edit(s)", len(edits)-len(skipped))
	if len(order) != len(before) {
		// Some blocks may have canceled each other. Report only the file count.
		summary = "patch"
	}
	res := fmt.Sprintf("applied %s across %d file(s): %s", summary, len(order), strings.Join(order, ", "))
	// Only the first spelling of each file is a key in after.
	for _, e := range edits {
		if _, ok := after[filepath.Clean(e.Path)]; !ok {
			res += " (multiple paths refer to the same file; edits were combined in order)"
			break
		}
	}
	if len(skipped) > 0 {
		res += fmt.Sprintf(" (skipped edit(s) %s: search and replace were identical — nothing to change there)", joinInts(skipped))
	}
	for _, p := range order {
		if w := whereChanged(before[p], after[p]); w != "" {
			res += "\n" + p + w
		}
	}
	for _, p := range order {
		switch {
		case strings.HasSuffix(p, ".go"):
			if err := CheckGoSyntax(p); err != nil {
				res += "\n[verify: " + p + " is not valid Go after this patch — " +
					strings.ReplaceAll(err.Error(), "\n", " ") + " — fix it before moving on]"
			}
		case hasPyJSSuffix(p):
			if err := CheckPyJSSyntax(p); err != nil {
				msg := strings.ReplaceAll(err.Error(), "\n", " ")
				if len(msg) > 200 {
					msg = msg[:200] + "…"
				}
				res += "\n[verify: " + p + " has a syntax error after this patch — " + msg + " — fix it before moving on]"
			}
		}
	}
	return res, nil
}

// ApplyPatchPreview computes each touched file's (before, after) with the SAME
// validation/errors as ApplyPatch but writes nothing — the diff-preview gate
// uses it to show, then faithfully apply, the identical change.
func ApplyPatchPreview(edits []PatchEdit) (order []string, before, after map[string]string, err error) {
	return planPatch(edits)
}

func hasPyJSSuffix(p string) bool {
	for _, x := range []string{".py", ".js", ".mjs", ".cjs"} {
		if strings.HasSuffix(p, x) {
			return true
		}
	}
	return false
}

func joinInts(ns []int) string {
	parts := make([]string, len(ns))
	for i, n := range ns {
		parts[i] = fmt.Sprint(n)
	}
	return strings.Join(parts, ", ")
}

// An exact search lost in an intermediate version can straddle either edge
// of a change. Include enough context for the longest search in this batch.
// Compare actual bytes so whitespace recovery has the same protection.
func consumedWindow(old, next string, margin int) string {
	start := 0
	for start < len(old) && start < len(next) && old[start] == next[start] {
		start++
	}
	end, other := len(old), len(next)
	for end > start && other > start && old[end-1] == next[other-1] {
		end--
		other--
	}
	return strings.Clone(old[max(0, start-margin):min(len(old), end+margin)])
}
