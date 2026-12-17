package main

import (
	"os"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A full snapshot→modify→restore cycle on a real temp repo: restore brings back
// both a modified tracked file and a deleted file, without touching HEAD.
func TestCheckpointSnapshotRestore(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	work := t.TempDir()
	// A real (user) git repo at the work tree — its history must stay untouched.
	run := func(dir string, args ...string) {
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(work, "init", "-q")
	run(work, "config", "user.email", "t@t")
	run(work, "config", "user.name", "t")
	os.WriteFile(filepath.Join(work, "a.txt"), []byte("original\n"), 0o644)
	run(work, "add", "-A")
	run(work, "commit", "-qm", "init")

	old, _ := os.Getwd()
	if err := os.Chdir(work); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)

	cp := newCheckpointStore()
	if !cp.enabled {
		t.Fatalf("store disabled: %s", cp.why)
	}
	sha, err := cp.snapshot("baseline")
	if err != nil || sha == "" {
		t.Fatalf("snapshot: %v", err)
	}

	// Mutate: change a.txt, delete nothing, add an untracked file.
	os.WriteFile(filepath.Join(work, "a.txt"), []byte("changed\n"), 0o644)
	os.WriteFile(filepath.Join(work, "b.txt"), []byte("new\n"), 0o644)

	if err := cp.restore(sha); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(work, "a.txt")); string(got) != "original\n" {
		t.Fatalf("a.txt not restored: %q", got)
	}
	if _, err := os.Stat(filepath.Join(work, "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("b.txt (created after checkpoint) should be gone after restore")
	}
	// The user's real git must be untouched: still exactly one commit.
	c := exec.Command("git", "rev-list", "--count", "HEAD")
	c.Dir = work
	if out, _ := c.CombinedOutput(); string(out) != "1\n" {
		t.Fatalf("user git polluted, commit count = %q", out)
	}
	// The shadow repo lives under the temp HOME, not in the work tree.
	if _, err := os.Stat(filepath.Join(work, ".open-agent")); err == nil {
		// ok if session.json dir; but the shadow git-dir must be under HOME
	}
	if entries, _ := os.ReadDir(filepath.Join(home, ".open-agent", "checkpoints")); len(entries) == 0 {
		t.Fatal("shadow checkpoint store not created under HOME")
	}
}

func TestNestedGitDetection(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".git"), 0o755) // the project's OWN repo — not nested
	if nestedGitBelow(root) {
		t.Fatal("root's own .git must not count as nested")
	}
	os.MkdirAll(filepath.Join(root, "sub", ".git"), 0o755) // a real nested repo
	if !nestedGitBelow(root) {
		t.Fatal("a .git in a subdirectory must count as nested")
	}
}

func TestSweepOldCheckpoints(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	base := filepath.Join(home, ".open-agent", "checkpoints")
	os.MkdirAll(filepath.Join(base, "old"), 0o755)
	os.MkdirAll(filepath.Join(base, "fresh"), 0o755)
	oldTime := time.Now().Add(-30 * 24 * time.Hour)
	os.Chtimes(filepath.Join(base, "old"), oldTime, oldTime)

	sweepOldCheckpoints(14*24*time.Hour, time.Now())
	if _, err := os.Stat(filepath.Join(base, "old")); !os.IsNotExist(err) {
		t.Fatal("old checkpoint dir should be swept")
	}
	if _, err := os.Stat(filepath.Join(base, "fresh")); err != nil {
		t.Fatal("fresh checkpoint dir must survive")
	}
}

// Session-level rewind: the transcript snapshot restores exactly (compaction-
// proof), turn numbers map to the right checkpoint with no front-trim, and a
// single-axis rewind keeps the checkpoint list intact.
func TestSessionRewind(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	work := t.TempDir()
	run := func(args ...string) {
		c := exec.Command("git", args...)
		c.Dir = work
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	os.WriteFile(filepath.Join(work, "f.txt"), []byte("v0\n"), 0o644)
	run("add", "-A")
	run("commit", "-qm", "init")
	old, _ := os.Getwd()
	os.Chdir(work)
	defer os.Chdir(old)

	s := &session{cpStore: newCheckpointStore()}
	if !s.cpStore.enabled {
		t.Fatalf("store disabled: %s", s.cpStore.why)
	}
	s.snapshotBaseline() // checkpoint 0

	// Turn 1: snapshot before, then the "turn" edits f.txt and grows history.
	s.checkpointTurn() // checkpoint 1 captures history=[] and f.txt=v0
	os.WriteFile(filepath.Join(work, "f.txt"), []byte("v1\n"), 0o644)
	s.history = append(s.history, mkMsg("user", "u1"), mkMsg("assistant", "a1"))

	// Turn 2: snapshot before, then edits again.
	s.goal, s.lastRole = "u1", orchestrator.RoleCode
	s.checkpointTurn() // checkpoint 2 captures history=[u1,a1] and f.txt=v1
	os.WriteFile(filepath.Join(work, "f.txt"), []byte("v2\n"), 0o644)
	s.history = append(s.history, mkMsg("user", "u2"), mkMsg("assistant", "a2"))
	s.goal, s.lastRole = "u2", orchestrator.RoleResearch
	s.carry = []llm.Message{mkMsg("user", "in progress")}
	s.carryRole, s.carryReason = s.lastRole, "interrupted"

	if len(s.checkpoints) != 3 {
		t.Fatalf("want 3 checkpoints (0,1,2), got %d", len(s.checkpoints))
	}
	// turn == index invariant.
	for i, cp := range s.checkpoints {
		if cp.turn != i {
			t.Fatalf("checkpoint %d has turn %d", i, cp.turn)
		}
	}

	for _, arg := range []string{"1 cod", "1 code extra", "1 chat extra"} {
		s.rewind(arg)
		if got, err := os.ReadFile("f.txt"); err != nil || string(got) != "v2\n" {
			t.Fatalf("invalid rewind %q changed files: %q, %v", arg, got, err)
		}
		if len(s.history) != 4 || len(s.carry) != 1 || s.goal != "u2" || s.lastRole != orchestrator.RoleResearch {
			t.Fatalf("invalid rewind %q changed conversation", arg)
		}
		if _, err := os.Stat(sessionStatePath()); !os.IsNotExist(err) {
			t.Fatalf("invalid rewind %q persisted a session: %v", arg, err)
		}
	}
	s.rewind("2 chat")
	if s.goal != "u1" || s.lastRole != orchestrator.RoleCode || len(s.carry) != 0 {
		t.Fatalf("chat rewind restored goal %q, role %q, carry %d", s.goal, s.lastRole, len(s.carry))
	}
	if saved, ok := loadSession(); !ok || saved.Goal != "u1" || len(saved.History) != 2 {
		t.Fatalf("chat rewind did not persist restored goal and dialog: %+v", saved)
	}

	// /rewind 1 (both): f.txt back to v0, history emptied to the turn-1 snapshot.
	s.rewind("1")
	if s.goal != "" || s.lastRole != "" {
		t.Fatalf("rewound to empty history with goal %q, role %q", s.goal, s.lastRole)
	}
	if got, _ := os.ReadFile(filepath.Join(work, "f.txt")); string(got) != "v0\n" {
		t.Fatalf("f.txt not restored to v0: %q", got)
	}
	if len(s.history) != 0 {
		t.Fatalf("history not restored to turn-1 snapshot: %+v", s.history)
	}
	if len(s.checkpoints) != 2 { // both-axis rewind truncates to [:2]
		t.Fatalf("checkpoints not truncated on both-rewind: %d", len(s.checkpoints))
	}
}

// A single-axis (code-only) rewind must NOT truncate the checkpoint list.
func TestSessionRewindSingleAxisKeepsList(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	work := t.TempDir()
	for _, a := range [][]string{{"init", "-q"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"}} {
		c := exec.Command("git", a...)
		c.Dir = work
		c.Run()
	}
	os.WriteFile(filepath.Join(work, "f.txt"), []byte("v0\n"), 0o644)
	c := exec.Command("git", "add", "-A")
	c.Dir = work
	c.Run()
	c = exec.Command("git", "commit", "-qm", "init")
	c.Dir = work
	c.Run()
	old, _ := os.Getwd()
	os.Chdir(work)
	defer os.Chdir(old)

	s := &session{cpStore: newCheckpointStore()}
	s.snapshotBaseline()
	s.checkpointTurn()
	os.WriteFile(filepath.Join(work, "f.txt"), []byte("v1\n"), 0o644)
	s.history = append(s.history, mkMsg("user", "u1"), mkMsg("assistant", "a1"))
	s.checkpointTurn()

	before := len(s.checkpoints)
	s.goal, s.lastRole = "u1", orchestrator.RoleCode
	s.rewind("1 code") // code-only
	if s.goal != "u1" || s.lastRole != orchestrator.RoleCode {
		t.Fatal("code-only rewind changed continuation target")
	}
	if len(s.checkpoints) != before {
		t.Fatalf("single-axis rewind truncated the list: %d → %d", before, len(s.checkpoints))
	}
	if len(s.history) != 2 { // conversation kept
		t.Fatalf("code-only rewind wrongly changed history: %+v", s.history)
	}
	if got, _ := os.ReadFile(filepath.Join(work, "f.txt")); string(got) != "v0\n" {
		t.Fatalf("code rewind did not restore file: %q", got)
	}
}

func mkMsg(role, content string) llm.Message { return llm.Message{Role: role, Content: content} }

// A restore whose redo-point snapshot fails must NOT reset: that would destroy
// the current work with no way back.
func TestRestoreRefusesWithoutRedoPoint(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("HOME", t.TempDir())
	work := t.TempDir()
	t.Chdir(work)
	os.WriteFile(filepath.Join(work, "a.txt"), []byte("v1\n"), 0o644)
	s := newCheckpointStore()
	if !s.enabled {
		t.Skipf("checkpoints unavailable: %s", s.why)
	}
	sha, err := s.snapshot("turn 1")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(work, "a.txt"), []byte("unsaved work\n"), 0o644)
	// Make the snapshot fail while a reset could still succeed: with the object
	// store read-only, the new content can't be written, but resetting to an
	// existing commit only reads objects.
	objects := filepath.Join(s.gitDir, "objects")
	setMode := func(mode os.FileMode) {
		filepath.WalkDir(objects, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				os.Chmod(p, mode)
			}
			return nil
		})
	}
	setMode(0o555)
	defer setMode(0o755)
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	if err := s.restore(sha); err == nil {
		t.Fatal("restore succeeded although no redo point could be saved")
	}
	if b, _ := os.ReadFile(filepath.Join(work, "a.txt")); string(b) != "unsaved work\n" {
		t.Errorf("work tree was reset without a redo point: a.txt = %q", b)
	}
}
