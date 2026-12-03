package tools

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// TestTestsWeakenedDeletedTestFile: deleting an EXISTING test file weakens the
// suite — the refactor guard must flag it and name the file.
func TestTestsWeakenedDeletedTestFile(t *testing.T) {
	dir, _ := initGoRepo(t, "return a + b")
	if err := os.Remove(filepath.Join(dir, "m_test.go")); err != nil {
		t.Fatal(err)
	}
	weakened, ev, ran := TestsWeakened(dir)
	if !ran {
		t.Fatal("a deleted existing test file should make the guard run")
	}
	if !weakened {
		t.Fatal("deleting an existing test file should be flagged as weakened")
	}
	if ev == "" {
		t.Error("evidence should name the deleted file")
	}
}

// TestTestsWeakenedDroppedAssertion: an existing test file that keeps its Test
// function but drops the t.Fatal assertion line is weakened.
func TestTestsWeakenedDroppedAssertion(t *testing.T) {
	dir, repo := initGoRepo(t, "return a + b")
	// Commit a multi-line version of the test at HEAD so the assertion sits on its
	// own line (the seed packs the whole test onto one line).
	writeFile(t, filepath.Join(dir, "m_test.go"),
		"package regress\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n")
	wt, _ := repo.Worktree()
	if _, err := wt.Add("m_test.go"); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Commit("multiline test", &git.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@t", When: time.Unix(2, 0)},
	}); err != nil {
		t.Fatal(err)
	}
	// Drop the assertion line, keeping the test (and its name).
	writeFile(t, filepath.Join(dir, "m_test.go"),
		"package regress\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\t_ = Add(1, 2)\n}\n")
	weakened, ev, ran := TestsWeakened(dir)
	if !ran {
		t.Fatal("a modified existing test file should make the guard run")
	}
	if !weakened {
		t.Fatalf("dropping the assertion line should be flagged as weakened, evidence=%q", ev)
	}
}

// TestTestsWeakenedPureRename: renaming only the callee identifier while keeping
// every assertion intact is NOT weakened.
func TestTestsWeakenedPureRename(t *testing.T) {
	dir, _ := initGoRepo(t, "return a + b")
	writeFile(t, filepath.Join(dir, "m.go"),
		"package regress\n\nfunc Add(a, b int) int { return a + b }\n\nfunc addFn(a, b int) int { return Add(a, b) }\n")
	writeFile(t, filepath.Join(dir, "m_test.go"),
		"package regress\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if addFn(1, 2) != 3 { t.Fatal(\"bad\") } }\n")
	if weakened, ev, _ := TestsWeakened(dir); weakened {
		t.Fatalf("a pure callee rename keeping assertions should NOT be weakened, evidence=%q", ev)
	}
}

// TestTestsWeakenedNewTestFile: an ADDED test file is not an existing test and is
// ignored (nothing to weaken) — ran may be false.
func TestTestsWeakenedNewTestFile(t *testing.T) {
	dir, _ := initGoRepo(t, "return a + b")
	writeFile(t, filepath.Join(dir, "extra_test.go"),
		"package regress\n\nimport \"testing\"\n\nfunc TestExtra(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\n")
	if weakened, ev, _ := TestsWeakened(dir); weakened {
		t.Fatalf("a newly added test file should not be flagged, evidence=%q", ev)
	}
}
