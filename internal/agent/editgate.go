package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/imhassla/open-agent/internal/tools"
)

// ApproveFunc decides whether a previewed file edit (rendered as a unified diff)
// should be applied: true → apply, false → reject (leave disk untouched).
type ApproveFunc func(path, diff string) bool

// approvalMu serializes every approval prompt (edits and commands) of the
// gated tools: parallel tool calls in one step must take turns on the console.
var approvalMu sync.Mutex

// GateEdits wraps the working-tree-mutating tools (write_file / edit_file, and
// go_fmt when write=true) in reg so each call PREVIEWS its change as a unified diff
// and calls approve BEFORE touching disk. A nil approve is a no-op (registry
// untouched) — so one-shot, the parallel DAG,
// spawned children, and auto-mode all stay byte-identical. A single shared mutex
// serializes the agent loop's parallel tool dispatch, so two edits in one assistant
// message can't race the shared console and the second edit's preview reflects the
// first's committed write. On approve the ORIGINAL handler runs (identical bytes +
// result string); on reject a non-error result tells the model the file is unchanged.
func GateEdits(reg *Registry, approve ApproveFunc) {
	if approve == nil {
		return
	}
	mu := &approvalMu
	for _, name := range []string{"write_file", "edit_file", "go_fmt", "apply_patch"} {
		t, ok := reg.Get(name)
		if !ok {
			continue
		}
		orig, nm := t.Handler, name
		t.Handler = func(ctx context.Context, args map[string]any) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if nm == "apply_patch" {
				// Multi-file: preview EVERY touched file as one concatenated diff so
				// the user approves the whole batch (matching its all-or-nothing apply).
				path, diff, err := previewPatch(args)
				if err != nil {
					return "", err
				}
				if diff == "" {
					return orig(ctx, args) // nothing would change → apply silently, no prompt
				}
				if approve(path, diff) {
					return orig(ctx, args)
				}
				return rejectMsg(path), nil
			}
			path, before, after, isNew, err := previewEdit(nm, args)
			if err != nil {
				return "", err // surfaced as "ERROR: ..." by dispatch; no prompt
			}
			if before == after && !isNew {
				return orig(ctx, args) // identical-content write to an EXISTING file → apply silently, no prompt
			}
			if approve(path, tools.UnifiedDiff(path, before, after, isNew)) {
				return orig(ctx, args) // APPLY: exactly the un-gated code path
			}
			return rejectMsg(path), nil // REJECT: disk untouched, model-facing feedback
		}
		reg.Register(t) // overwrites by name; order unchanged → tool-schema prefix stable
	}
}

// previewPatch renders an apply_patch call as one concatenated unified diff over
// every touched file, with the SAME validation/errors as the apply path. The
// returned "path" is a summary label for the approve prompt.
func previewPatch(args map[string]any) (path, diff string, err error) {
	edits, err := parsePatchEdits(args)
	if err != nil {
		return "", "", err
	}
	order, before, after, err := tools.ApplyPatchPreview(edits)
	if err != nil {
		return "", "", err
	}
	var sb strings.Builder
	for _, p := range order {
		if before[p] == after[p] {
			continue
		}
		sb.WriteString(tools.UnifiedDiff(p, before[p], after[p], false))
		sb.WriteString("\n")
	}
	label := strings.Join(order, ", ")
	if len(order) > 3 {
		label = fmt.Sprintf("%s, … (%d files)", strings.Join(order[:3], ", "), len(order))
	}
	return label, strings.TrimRight(sb.String(), "\n"), nil
}

func previewEdit(name string, args map[string]any) (path, before, after string, isNew bool, err error) {
	path = argStr(args, "path")
	switch name {
	case "write_file":
		before, after, isNew, err = tools.WriteFilePreview(path, argStr(args, "content"))
		if err == nil && argBool(args, "append") {
			after = before + argStr(args, "content")
		}
		if err == nil && !argBool(args, "append") && !argBool(args, "overwrite") {
			// The apply path would refuse it: never ask a person to approve a
			// write that then fails.
			err = tools.CheckShrink(path, argStr(args, "content"))
		}
	case "edit_file":
		before, after, err = tools.EditFilePreview(path, argStr(args, "old_string"), argStr(args, "new_string"), argBool(args, "replace_all"))
	case "go_fmt":
		// go_fmt mutates the tree ONLY with write=true; write=false returns formatted
		// text without writing, so leave before==after (silent passthrough — nothing to
		// gate). With write=true, preview src → gofmt'd output, then apply via the orig.
		if argBool(args, "write") {
			before, after, err = tools.GoFmtPreview(path)
		}
	}
	return path, before, after, isNew, err
}

// rejectedPrefix opens rejectMsg; dispatch skips the post-edit check on it
// (nothing was written, so a pre-existing error is not this step's doing).
const rejectedPrefix = "The user REJECTED this edit"

func declinedEditResult(result string) bool {
	return strings.HasPrefix(result, rejectedPrefix) || strings.HasPrefix(result, commandRejectMsg)
}

func rejectMsg(path string) string {
	return rejectedPrefix + " to " + path + "; it was NOT written to disk and the file is unchanged. " +
		"Do not re-apply the identical change — revise your approach or ask the user what they would prefer before editing again."
}
