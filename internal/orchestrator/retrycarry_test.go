package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/llm"
)

// A code task that fails verification is retried from the failed attempt's
// transcript: the retry sees what the attempt read and does not read it again.
func TestVerifyRetryCarriesTheAttempt(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("NOTES-CONTENT"), 0o644)
	var retrySawNotes, retryCalls int
	model := &inspectSkillModel{inspect: func(msgs []llm.Message, _ llm.ChatOptions) (*llm.Response, error) {
		var joined strings.Builder
		for _, m := range msgs {
			joined.WriteString(m.Content)
		}
		if strings.Contains(joined.String(), "FAILED verification") {
			retryCalls++
			for _, m := range msgs {
				if m.Role == "tool" && strings.Contains(m.Content, "NOTES-CONTENT") {
					retrySawNotes++
				}
			}
			return &llm.Response{Message: llm.Message{Role: "assistant", Content: "good"}}, nil
		}
		if strings.Contains(joined.String(), "NOTES-CONTENT") {
			return &llm.Response{Message: llm.Message{Role: "assistant", Content: "bad"}}, nil
		}
		return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "r1", Type: "function",
			Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"notes.txt"}`}}}}}, nil
	}}
	d := testDeps(t, model)
	art, err := runWithVerify(context.Background(), d, Task{ID: "t", Role: RoleCode, Goal: "summarize notes.txt"}, nil, budget.New(30, 0, 0, 0), DefaultRunner, contentVerifier{}, 1)
	if err != nil || art.Content != "good" {
		t.Fatalf("art = %+v, err = %v", art, err)
	}
	if retryCalls == 0 || retrySawNotes == 0 {
		t.Fatalf("retry calls %d, saw the attempt's read %d times", retryCalls, retrySawNotes)
	}
	if art.Transcript != nil {
		t.Fatal("the transcript leaked out of runWithVerify")
	}
}

// The Go tools are offered in a Go project only.
func TestGoToolsOnlyInGoProjects(t *testing.T) {
	d := testDeps(t, nil)
	has := func() bool {
		_, ok := RegistryFor(RoleCode, d, nil, "").Get("go_replace_func")
		return ok
	}
	dir := t.TempDir()
	t.Chdir(dir)
	os.WriteFile(filepath.Join(dir, "scan.py"), []byte("print(1)\n"), 0o644)
	if has() {
		t.Fatal("go tools offered in a Python project")
	}
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o644)
	sub := filepath.Join(dir, "cmd", "x")
	os.MkdirAll(sub, 0o755)
	t.Chdir(sub)
	if !has() {
		t.Fatal("go tools missing under a go.mod")
	}
}
