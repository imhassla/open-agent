package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadFileAcceptsStringRange(t *testing.T) {
	t.Chdir(t.TempDir())
	var b strings.Builder
	for i := 1; i <= 2000; i++ {
		fmt.Fprintf(&b, "row %d\n", i)
	}
	os.WriteFile("f.txt", []byte(b.String()), 0o644)
	tool, _ := CoreTools().Get("read_file")
	out, err := tool.Handler(context.Background(), map[string]any{"path": "f.txt", "start": "1200", "end": "1202"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "row 1200") || strings.Contains(out, "row 1\n") {
		t.Fatalf("string start/end must select the range:\n%s", out)
	}
}

func TestWriteFileRefusesToTruncateALargeFile(t *testing.T) {
	t.Chdir(t.TempDir())
	os.WriteFile("big.py", []byte(strings.Repeat("x = 1\n", 800)), 0o644)
	tool, _ := CoreTools().Get("write_file")
	if _, err := tool.Handler(context.Background(), map[string]any{"path": "big.py", "content": "x = 1\n"}); err == nil {
		t.Fatal("a 800→1 line overwrite must be refused")
	}
	if got, _ := os.ReadFile("big.py"); len(got) != 800*6 {
		t.Fatal("the refused write must not touch the file")
	}
	if _, err := tool.Handler(context.Background(), map[string]any{"path": "big.py", "content": "x = 1\n", "overwrite": true}); err != nil {
		t.Fatalf("overwrite=true is an intentional rewrite: %v", err)
	}
}

func TestPostEditVerify_SessionCodeWorker(t *testing.T) {
	p := filepath.Join(t.TempDir(), "broken.go")
	os.WriteFile(p, []byte("package x\nfunc F() {\n"), 0o644)
	a := &Agent{VerifyEdits: true} // interactive code worker: not apply-gated
	if note := a.postEditVerify("write_file", mutatingTool(), map[string]any{"path": p}); !strings.Contains(note, "not valid Go") {
		t.Fatalf("a session code worker must get the parse check, got %q", note)
	}
}

func TestMixedNoopBatchIsNotANoop(t *testing.T) {
	mixed := map[string]any{"edits": []any{
		map[string]any{"path": "a.py", "search": "x", "replace": "x"},
		map[string]any{"path": "a.py", "search": "y", "replace": "z"},
	}}
	if msg := noopEditMessage("apply_patch", mixed); msg != "" {
		t.Fatalf("a batch with a real block must reach the tool, got %q", msg)
	}
	only := map[string]any{"edits": []any{map[string]any{"path": "a.py", "search": "x", "replace": "x"}}}
	if msg := noopEditMessage("apply_patch", only); !strings.Contains(msg, "no-op") {
		t.Fatalf("an all-no-op batch is still refused, got %q", msg)
	}
}

func TestScriptEditIsSyntaxChecked(t *testing.T) {
	t.Chdir(t.TempDir())
	os.WriteFile("m.go", []byte("package m\n\nfunc F() {}\n"), 0o644)
	os.WriteFile("other.go", []byte("package m\n"), 0o644)
	a := &Agent{VerifyEdits: true}
	args := map[string]any{"command": "sed -i '' 's/{}/{/' m.go && cat other.go"}
	snap := a.scriptTargets("bash", args)
	if len(snap) != 2 {
		t.Fatalf("both named files are watched, got %v", snap)
	}
	time.Sleep(10 * time.Millisecond)
	os.WriteFile("m.go", []byte("package m\n\nfunc F() {\n"), 0o644) // what the script did
	note := scriptEditVerify(snap)
	if !strings.Contains(note, "changed m.go") || strings.Contains(note, "other.go") {
		t.Fatalf("only the broken, changed file is reported: %q", note)
	}
	if (&Agent{}).scriptTargets("bash", args) != nil {
		t.Fatal("non-code agents are not watched")
	}
}

func TestGateDoesNotAskForARefusedTruncation(t *testing.T) {
	t.Chdir(t.TempDir())
	os.WriteFile("big.py", []byte(strings.Repeat("x = 1\n", 800)), 0o644)
	asked := 0
	write, _ := gateReg(func(string, string) bool { asked++; return true })
	if _, err := write(context.Background(), map[string]any{"path": "big.py", "content": "x = 1\n"}); err == nil {
		t.Fatal("the truncating write must be refused")
	}
	if asked != 0 {
		t.Fatalf("a person must not be asked to approve a write that would be refused (asked %d)", asked)
	}
}
