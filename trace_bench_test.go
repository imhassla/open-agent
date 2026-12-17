package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/event"
)

// A compact digest and a large escaped tool payload share the same trace line.
func BenchmarkReplayToolOutput(b *testing.B) {
	line, err := json.Marshal(event.Event{Kind: "toolres", Text: "bash ok", Tool: &event.ToolDetail{Output: strings.Repeat("log line\n", 4096)}})
	if err != nil {
		b.Fatal(err)
	}
	trace := strings.Repeat(string(line)+"\n", 16)
	b.SetBytes(int64(len(trace)))
	b.ReportAllocs()
	for b.Loop() {
		renderTrace(strings.NewReader(trace), io.Discard, "bench")
	}
}
