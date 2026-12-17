package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShadowPackageHeaders(t *testing.T) {
	t.Chdir(t.TempDir())
	source := "/*\npackage ghost\n*/\n" + strings.Repeat("// license\n", 70) + "package\tactual /* package note */\n"
	mustWrite(t, "base.go", source)
	if err := checkShadowPackage("child/ghost.go", "package ghost\n"); err != nil {
		t.Errorf("comment mistaken for package: %v", err)
	}
	if err := checkShadowPackage("child/real.go", "package actual\n"); err == nil {
		t.Error("missed actual package")
	}
	writeFile(t, "child/real.go", "package actual\n")
	writeFile(t, "other/ghost.go", "package ghost\n")
	if got := FindShadowPackages("."); len(got) != 1 || !strings.HasPrefix(got[0], "child (package actual shadows .)") {
		t.Fatalf("unexpected shadows %v", got)
	}
}

func TestShadowLiteralDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	root := "project[dev]"
	writeFile(t, root+"/base.go", "package sample\n")
	writeFile(t, root+"/a/child.go", "package sample\n")
	writeFile(t, root+"/pkg.py", "")
	writeFile(t, root+"/pkg/__init__.py", "")
	if got := FindShadowPackages(root + "/"); len(got) != 2 {
		t.Errorf("shadow findings: %v", got)
	}
	if err := checkShadowPackage(root+"/fresh/new.go", "package sample\n"); err == nil {
		t.Error("write guard missed literal directory")
	}
}

func BenchmarkShadowScan(b *testing.B) {
	root := b.TempDir()
	data := []byte("package leaf\n" + strings.Repeat("// generated code\n", 8192))
	for i := range 48 {
		dir := filepath.Join(root, fmt.Sprint(i))
		if err := os.Mkdir(dir, 0755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "code.go"), data, 0600); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		if found := FindShadowPackages(root); len(found) > 0 {
			b.Fatal(found)
		}
	}
}

func TestShadowRootIsNotItsOwnParent(t *testing.T) {
	t.Chdir(t.TempDir())
	mustWrite(t, "root.py", "")
	mustWrite(t, "base.go", "package base\n")
	if got := FindShadowPackages("."); len(got) != 0 {
		t.Errorf("unexpected shadows %v", got)
	}
	if got := FindShadowPackages("base.go"); len(got) != 0 {
		t.Errorf("file root: %v", got)
	}
}
