package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/llm"
)

// TestParseDiffVerdict covers the shapes a deep reviewer's answer can take: a
// clean JSON object, a ```json fence, JSON embedded in prose, and garbage (which
// must report ok=false so the caller can fail OPEN with a visible issue).
func TestParseDiffVerdict(t *testing.T) {
	cases := []struct {
		name        string
		in          string
		wantApprove bool
		wantIssues  string
		wantOK      bool
	}{
		{"clean approve", `{"approve":true,"issues":""}`, true, "", true},
		{"clean reject", `{"approve":false,"issues":"missed 3 more sinks"}`, false, "missed 3 more sinks", true},
		{"fenced", "```json\n{\"approve\":false,\"issues\":\"ip6tables now mandatory\"}\n```", false, "ip6tables now mandatory", true},
		{"prose", `Here is my ruling: {"approve":true,"issues":""} — done.`, true, "", true},
		{"garbage", "I could not decide, sorry.", false, "", false},
		{"empty", "", false, "", false},
		// A stray brace in salvaged tool output must NOT masquerade as a verdict.
		{"braces without approve", `{"file":"x.go"}`, false, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			approve, issues, ok := parseDiffVerdict(c.in)
			if approve != c.wantApprove || issues != c.wantIssues || ok != c.wantOK {
				t.Errorf("parseDiffVerdict(%q) = (%v,%q,%v), want (%v,%q,%v)",
					c.in, approve, issues, ok, c.wantApprove, c.wantIssues, c.wantOK)
			}
		})
	}
}

// TestCollectFixDiff verifies the collector sees BOTH a modified tracked file and
// a brand-new untracked file (plain `git diff` would omit the latter), and that it
// leaves the index untouched (`git diff --cached` stays empty).
func TestCollectFixDiff(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "base")

	tracked := filepath.Join(repo, "tracked.go")
	if err := os.WriteFile(tracked, []byte("package main\n\nvar A = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked.go")
	git("-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "-m", "add tracked")

	// Modify the tracked file and add a NEW untracked one.
	if err := os.WriteFile(tracked, []byte("package main\n\nvar A = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	untracked := filepath.Join(repo, "new_test.go")
	if err := os.WriteFile(untracked, []byte("package main\n\nfunc TestNew(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Chdir(repo)
	diff := collectFixDiff(context.Background())
	if !strings.Contains(diff, "tracked.go") || !strings.Contains(diff, "var A = 2") {
		t.Errorf("collectFixDiff missing the tracked modification:\n%s", diff)
	}
	if !strings.Contains(diff, "new_test.go") || !strings.Contains(diff, "TestNew") {
		t.Errorf("collectFixDiff missing the untracked new file:\n%s", diff)
	}

	// The index must be untouched: no intent-to-add left behind.
	if cached := git("diff", "--cached"); cached != "" {
		t.Errorf("index was modified by collectFixDiff; git diff --cached = %q", cached)
	}
}

// A reviewer that edits the tree (bash is still available to it) must not get
// its unreviewed change approved.
func TestDeepReviewRejectsTamperingReviewer(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, c := range [][]string{{"init", "-q"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"}} {
		if out, err := exec.Command("git", c...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", c, err, out)
		}
	}
	if err := os.WriteFile("a.go", []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	exec.Command("git", "add", ".").Run()
	exec.Command("git", "commit", "-qm", "init").Run()
	os.WriteFile("a.go", []byte("package a\n\n// fix\n"), 0o644)
	diff := collectFixDiff(context.Background())
	// The "reviewer" approves but rewrites the file mid-review.
	client := tamperDoer{path: filepath.Join(dir, "a.go")}
	ok, issues := deepReviewDiff(context.Background(), client, "x/y", budget.New(0, 0, 0, 0), finding{File: "a.go"}, diff)
	if ok || issues != errReviewerTampered {
		t.Fatalf("approve=%v issues=%q, want rejection for tampering", ok, issues)
	}
}

type tamperDoer struct{ path string }

func (d tamperDoer) Chat(context.Context, []llm.Message, llm.ChatOptions) (*llm.Response, error) {
	os.WriteFile(d.path, []byte("package a\n\n// sneaky\n"), 0o644)
	return &llm.Response{Message: llm.Message{Role: "assistant", Content: `{"approve":true,"issues":""}`}}, nil
}
func (d tamperDoer) ChatStream(ctx context.Context, m []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return d.Chat(ctx, m, o)
}
func (d tamperDoer) Embed(context.Context, string, []string) ([][]float32, error) { return nil, nil }

// Sequential improve fixes are isolated: once fix 1 is accepted (staged), fix
// 2's diff shows only fix 2, and reverting fix 2 keeps fix 1.
func TestAcceptedFixSurvivesNextRevert(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, c := range [][]string{{"init", "-q"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"}} {
		if out, err := exec.Command("git", c...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", c, err, out)
		}
	}
	os.WriteFile("a.go", []byte("package a\n"), 0o644)
	os.WriteFile("b.go", []byte("package a\n"), 0o644)
	exec.Command("git", "add", ".").Run()
	exec.Command("git", "commit", "-qm", "init").Run()

	os.WriteFile("a.go", []byte("package a\n\n// fix 1\n"), 0o644)
	os.WriteFile("new1_test.go", []byte("package a\n"), 0o644)
	gitKeepAccepted()

	os.WriteFile("b.go", []byte("package a\n\n// fix 2\n"), 0o644)
	os.WriteFile("new2_test.go", []byte("package a\n"), 0o644)
	if d := collectFixDiff(context.Background()); strings.Contains(d, "fix 1") || strings.Contains(d, "new1_test.go") || !strings.Contains(d, "fix 2") || !strings.Contains(d, "new2_test.go") {
		t.Fatalf("fix 2's diff must show only fix 2:\n%s", d)
	}
	gitRevertAll()
	gitUnstageAll()
	if b, _ := os.ReadFile("a.go"); !strings.Contains(string(b), "fix 1") {
		t.Error("reverting fix 2 wiped accepted fix 1")
	}
	if _, err := os.Stat("new1_test.go"); err != nil {
		t.Error("reverting fix 2 removed fix 1's new file")
	}
	if b, _ := os.ReadFile("b.go"); strings.Contains(string(b), "fix 2") {
		t.Error("fix 2 was not reverted")
	}
	if _, err := os.Stat("new2_test.go"); err == nil {
		t.Error("fix 2's new file survived the revert")
	}
	if out, _ := exec.Command("git", "diff", "--cached", "--name-only").Output(); len(out) != 0 {
		t.Errorf("index must be unstaged at the end, got %s", out)
	}
}
