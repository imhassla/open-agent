package tools

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestGrepResumeAfterOversizedLines(t *testing.T) {
	t.Chdir(t.TempDir())
	big := strings.Repeat("x", 1<<20)
	mustWrite(t, "log", big+"needle\r\n"+big+"\nneedle\r\n"+big[6:]+"found\nneedle")
	got, err := Grep(t.Context(), "needle|found", "log", 20)
	for _, want := range []string{"log:3:needle", "log:4:", "found", "log:5:needle", "warnings"} {
		if err != nil || !strings.Contains(got, want) {
			t.Errorf("missing %q, got %q, %v", want, got, err)
		}
	}
	if strings.Contains(got, "log:1:") || strings.Contains(got, "log:2:") {
		t.Fatalf("partial match in skipped line: %q", got)
	}
}

func BenchmarkGrepOversized(b *testing.B) {
	b.Chdir(b.TempDir())
	data := strings.Repeat("x", 1<<20) + "\n"
	for i := range 12 {
		if err := os.WriteFile(fmt.Sprintf("%d.log", i), []byte(data), 0600); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		if got, err := Grep(b.Context(), "needle", ".", 100); err != nil || !strings.Contains(got, "warnings") {
			b.Fatal(err)
		}
	}
}
