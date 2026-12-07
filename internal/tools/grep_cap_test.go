package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// One huge matching line, a binary file and a flood of matches each stay
// small in the result.
func TestGrepBoundsOutput(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "bundle.js"), []byte("var token=\""+strings.Repeat("a", 400<<10)+"\";\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "cap.pcap"), append([]byte{0xd4, 0xc3, 0xb2, 0xa1, 0, 0}, []byte("xx token=secret xx\n")...), 0o644)
	out, err := Grep(context.Background(), "token", dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > 2000 {
		t.Fatalf("grep returned %d bytes", len(out))
	}
	if !strings.Contains(out, "cap.pcap: binary file matches") || !strings.Contains(out, "…[line is ") {
		t.Fatalf("out = %q", out)
	}

	many := filepath.Join(dir, "many.txt")
	os.WriteFile(many, []byte(strings.Repeat("token "+strings.Repeat("b", 250)+"\n", 120)), 0o644)
	out, _ = Grep(context.Background(), "token", many, 0)
	if len(out) > grepTotalMax+500 || !strings.Contains(out, "output capped") {
		t.Fatalf("flood: %d bytes, tail %q", len(out), out[max(len(out)-120, 0):])
	}
}
