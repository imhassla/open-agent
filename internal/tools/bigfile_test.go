package tools

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func bigFile(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	return b.String()
}

func TestCheckShrinkGuardsLargeFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "big.txt", bigFile(1000))
	writeFile(t, "small.txt", bigFile(50))
	if err := CheckShrink("big.txt", "only\nthree\nlines\n"); err == nil || !strings.Contains(err.Error(), "edit_file or apply_patch") || strings.Contains(err.Error(), "overwrite=") {
		t.Fatalf("a 1000→3 line overwrite must be refused, got %v", err)
	}
	if err := CheckShrink("big.txt", bigFile(600)); err != nil {
		t.Fatalf("keeping most of the file is fine: %v", err)
	}
	if err := CheckShrink("small.txt", "x\n"); err != nil {
		t.Fatalf("small files are not guarded: %v", err)
	}
	if err := CheckShrink("new.txt", "x\n"); err != nil {
		t.Fatalf("new files are not guarded: %v", err)
	}
}

func TestEditReportsWhereInLargeFile(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "big.txt", bigFile(500))
	msg, err := EditFile("big.txt", "line 300\n", "line 300\nnew a\nnew b\n", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "first change at line 301; the file now has 502 lines (was 500)") {
		t.Fatalf("edit result = %q", msg)
	}
	out, err := ApplyPatch([]PatchEdit{{Path: "big.txt", Search: "line 10\n", Replace: "line ten\n"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "big.txt — first change at line 10; the file now has 502 lines") {
		t.Fatalf("apply_patch result = %q", out)
	}
}

func TestApplyPatchNamesOverlappingBlocks(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "f.go", "package f\n\nfunc F() {\n\ty := 2\n\treturn\n}\n")
	_, err := ApplyPatch([]PatchEdit{
		{Path: "f.go", Search: "y := 2", Replace: "y := 20"},
		{Path: "f.go", Search: "\ty := 2\n\treturn\n", Replace: "\ty := 3\n\treturn\n"},
	})
	if err == nil || !strings.Contains(err.Error(), "edit 2") || !strings.Contains(err.Error(), "earlier edit of this same batch") {
		t.Fatalf("want an overlap diagnosis for edit 2, got %v", err)
	}
	if got, _ := os.ReadFile("f.go"); !strings.Contains(string(got), "y := 2\n") {
		t.Fatal("nothing may be written")
	}
}

func TestApplyPatchChecksPythonSyntax(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	t.Chdir(t.TempDir())
	writeFile(t, "g.py", "def g():\n    return 1\n")
	out, err := ApplyPatch([]PatchEdit{{Path: "g.py", Search: "return 1", Replace: "return (1"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "[verify: g.py has a syntax error") {
		t.Fatalf("apply_patch must report the broken Python: %q", out)
	}
}

func TestOutlineListsIndentedMethods(t *testing.T) {
	var b strings.Builder
	b.WriteString("class Foo:\n")
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&b, "    def m%d(self):\n        return %d\n\n", i, i)
	}
	out := outlineAfter([]byte(b.String()), 10)
	if !strings.Contains(out, "    def m50(self):") {
		t.Fatalf("indented methods missing from the outline:\n%s", out)
	}
	if !strings.Contains(out, "more — grep -n") {
		t.Fatalf("the overflow must say how many were left out:\n%s", out)
	}
}

func TestApplyPatchSkipsUnchangedBlocks(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "a.py", "x = 1\ny = 2\n")
	out, err := ApplyPatch([]PatchEdit{
		{Path: "a.py", Search: "x = 1", Replace: "x = 1"},
		{Path: "a.py", Search: "y = 2", Replace: "y = 3"},
	})
	if err != nil {
		t.Fatalf("a batch with one unchanged block must still apply the rest: %v", err)
	}
	if !strings.Contains(out, "applied 1 edit(s)") || !strings.Contains(out, "skipped edit(s) 1") {
		t.Fatalf("result = %q", out)
	}
	if got, _ := os.ReadFile("a.py"); string(got) != "x = 1\ny = 3\n" {
		t.Fatalf("disk = %q", got)
	}
	if _, err := ApplyPatch([]PatchEdit{{Path: "a.py", Search: "y = 3", Replace: "y = 3"}}); err == nil {
		t.Fatal("a batch of only unchanged blocks is still an error")
	}
}

func TestNoopBlockMustStillMatch(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "a.py", "x = 1\ny = 2\n")
	_, err := ApplyPatch([]PatchEdit{
		{Path: "a.py", Search: "not here", Replace: "not here"},
		{Path: "a.py", Search: "y = 2", Replace: "y = 3"},
	})
	if err == nil || !strings.Contains(err.Error(), "edit 1: search text not found") {
		t.Fatalf("an unchanged block whose text is missing is a miss, not a skip: %v", err)
	}
}

func TestOutlineKeepsTopLevelAfterBigClass(t *testing.T) {
	var b strings.Builder
	b.WriteString("x = 1\nclass Foo:\n")
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&b, "    def m%d(self):\n        pass\n", i)
	}
	b.WriteString("class Bar:\n    pass\n\ndef top_level():\n    pass\n")
	out := outlineAfter([]byte(b.String()), 1)
	if !strings.Contains(out, "class Bar") || !strings.Contains(out, "def top_level") {
		t.Fatalf("top-level declarations after a big class must stay in the outline:\n%s", out)
	}
}
