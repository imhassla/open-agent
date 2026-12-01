package agent

import (
	"strings"
	"testing"
)

// noteStuck catches the loop noteRepeat cannot see: the same error text coming
// back for a tool while the arguments keep changing.
func TestNoteStuckSameErrorVaryingArgs(t *testing.T) {
	a := &Agent{}
	err := "ERROR: mcp tool error: pass exactly one of every, before, bookmarks, or max_mb"
	// Attempts 1 and 2: plain error, no nudge yet.
	for i := 0; i < stuckThreshold-1; i++ {
		if got := a.noteStuck("doc_split", err); got != err {
			t.Fatalf("attempt %d should pass through, got %q", i+1, got)
		}
	}
	// Attempt 3: the nudge fires, ERROR: prefix preserved.
	got := a.noteStuck("doc_split", err)
	if !strings.HasPrefix(got, "ERROR:") || !strings.Contains(got, "SAME error 3 times") || !strings.Contains(got, "re-read it literally") {
		t.Fatalf("expected stuck nudge with ERROR: prefix, got %q", got)
	}
	// A DIFFERENT error resets the counter.
	other := "ERROR: mcp tool error: doc 2 is not open"
	if got := a.noteStuck("doc_split", other); got != other {
		t.Fatalf("different error must reset, got %q", got)
	}
	// A success clears the record entirely.
	if got := a.noteStuck("doc_split", "applied"); got != "applied" {
		t.Fatalf("success must pass through, got %q", got)
	}
	if got := a.noteStuck("doc_split", err); got != err {
		t.Fatalf("after success the first error is plain again, got %q", got)
	}
	// Counters are per tool.
	a.noteStuck("doc_open", err)
	a.noteStuck("doc_open", err)
	if got := a.noteStuck("doc_split", err); strings.Contains(got, "SAME error") {
		t.Fatalf("doc_open's attempts leaked into doc_split: %q", got)
	}
}
