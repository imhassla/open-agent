package agent

import (
	"github.com/imhassla/open-agent/internal/llm"
	"os"
	"testing"
)

func TestPatchSnapshotAliases(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("a", []byte("alpha beta"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link("a", "alias"); err != nil {
		t.Skip(err)
	}
	a := Agent{Registry: CoreTools()}
	tc := llm.ToolCall{Function: llm.FunctionCall{Name: "apply_patch", Arguments: `{"edits":[{"path":"a","search":"alpha","replace":"A"},{"path":"alias","search":"beta","replace":"B"}]}`}}
	snaps := a.snapshotEditTargets(tc)
	if len(snaps) != 1 || snaps[0].path != "a" {
		t.Fatalf("snapshots: %+v", snaps)
	}
}
