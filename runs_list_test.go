package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func seedRunHistory(t testing.TB, count int) string {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < count; i++ {
		rd := filepath.Join(dir, fmt.Sprintf("run-%03d", i))
		if err := os.Mkdir(rd, 0700); err != nil {
			t.Fatal(err)
		}
		write := func(name, data string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(rd, name), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if i%2 == 0 {
			write("plan.json", `{"Goal":"goal","Tasks":[{},{}]}`)
		} else {
			write("meta.json", `{"kind":"code","goal":"work"}`)
		}
		// Use different line counts and no trailing newline to exercise reader reuse.
		write("events.jsonl", strings.Repeat("{\"Kind\":\"step\",\"Cost\":0.01}\n", i%7)+`bad line
{"Kind":"task","Cost":99}
{"Kind":"llm","Cost":0.002}`)
	}
	return dir
}

func TestListRunsOrdered(t *testing.T) {
	const n = 23
	dir := seedRunHistory(t, n)
	var out, warnings bytes.Buffer
	listRunsTo(dir, &out, &warnings)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != n+1 || warnings.Len() != 0 {
		t.Fatalf("rows=%d warnings=%s", len(lines), warnings.String())
	}
	for i := 0; i < n; i++ {
		tasks, goal := 2, "goal"
		if i%2 != 0 {
			tasks, goal = 1, "[code] work"
		}
		want := fmt.Sprintf("%-22s %5d %6d %10.4f  %s", fmt.Sprintf("run-%03d", i), tasks, i%7, 0.002+0.01*float64(i%7), goal)
		if got := lines[n-i]; got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func BenchmarkListRuns(b *testing.B) {
	dir := seedRunHistory(b, 128)
	b.ReportAllocs()
	for b.Loop() {
		listRunsTo(dir, io.Discard, io.Discard)
	}
}
