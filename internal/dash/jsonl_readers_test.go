package dash

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// bigLine returns a line of roughly 3 MiB built from filler plus the given
// prefix/suffix so it can be made valid or invalid JSON.
func bigLine(prefix, suffix string) string {
	const target = 3 << 20
	filler := strings.Repeat("x", target-len(prefix)-len(suffix))
	return prefix + filler + suffix
}

func writeLines(t *testing.T, path string, lines []string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func decodeRaw(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("unmarshal %q: %v", raw, err)
	}
	return s
}

func TestTailJSONL(t *testing.T) {
	valid := func(s string) string {
		b, _ := json.Marshal(s)
		return string(b)
	}

	t.Run("last three of five", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "log.jsonl")
		writeLines(t, path, []string{
			valid("a"),
			"",
			valid("b"),
			bigLine(`{"pad":"`, `"}`), // valid JSON object, 3 MiB
			"",
			valid("c"),
			valid("d"),
			valid("e"),
		})
		got := tailJSONL(path, 3)
		if len(got) != 3 {
			t.Fatalf("want 3 entries, got %d", len(got))
		}
		for i, want := range []string{"c", "d", "e"} {
			if s := decodeRaw(t, got[i]); s != want {
				t.Errorf("entry %d = %q, want %q", i, s, want)
			}
		}
	})

	t.Run("n larger than file with valid big line", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "log.jsonl")
		writeLines(t, path, []string{
			valid("a"),
			valid("b"),
			bigLine(`{"pad":"`, `"}`),
			valid("c"),
			valid("d"),
		})
		got := tailJSONL(path, 10)
		if len(got) != 5 {
			t.Fatalf("want 5 entries, got %d", len(got))
		}
		// Entries: a, b, <big object>, c, d.
		for i, want := range []string{"a", "b", "", "c", "d"} {
			if i == 2 {
				continue // the big object, checked only for presence
			}
			if s := decodeRaw(t, got[i]); s != want {
				t.Errorf("entry %d = %q, want %q", i, s, want)
			}
		}
	})

	t.Run("garbage big line skipped", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "log.jsonl")
		writeLines(t, path, []string{
			valid("a"),
			bigLine("garbage", ""),
			valid("b"),
			valid("c"),
		})
		got := tailJSONL(path, 10)
		if len(got) != 3 {
			t.Fatalf("want 3 entries, got %d", len(got))
		}
		for i, want := range []string{"a", "b", "c"} {
			if s := decodeRaw(t, got[i]); s != want {
				t.Errorf("entry %d = %q, want %q", i, s, want)
			}
		}
	})

	t.Run("missing file", func(t *testing.T) {
		if got := tailJSONL(filepath.Join(t.TempDir(), "nope.jsonl"), 5); got != nil {
			t.Errorf("want nil, got %v", got)
		}
	})
}

// telemetryLines builds n numbered JSON lines.
func telemetryLines(n int) []string {
	lines := make([]string, n)
	for i := 0; i < n; i++ {
		lines[i] = fmt.Sprintf(`{"n":%d}`, i)
	}
	return lines
}

func getTelemetry(t *testing.T, dataDir string) []json.RawMessage {
	t.Helper()
	server := New(dataDir)
	req := httptest.NewRequest("GET", "/api/telemetry", nil)
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var out []json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

func writeTelemetry(t *testing.T, dataDir string, lines []string) {
	t.Helper()
	dir := filepath.Join(dataDir, "telemetry")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeLines(t, filepath.Join(dir, "runs.jsonl"), lines)
}

func TestHandleTelemetryWindow(t *testing.T) {
	t.Run("250 lines yields last 200", func(t *testing.T) {
		dir := t.TempDir()
		writeTelemetry(t, dir, telemetryLines(250))
		got := getTelemetry(t, dir)
		if len(got) != 200 {
			t.Fatalf("want 200, got %d", len(got))
		}
		var first, last struct{ N int }
		json.Unmarshal(got[0], &first)
		json.Unmarshal(got[len(got)-1], &last)
		if first.N != 50 || last.N != 249 {
			t.Errorf("range = %d..%d, want 50..249", first.N, last.N)
		}
	})

	t.Run("blank lines occupy slots", func(t *testing.T) {
		dir := t.TempDir()
		lines := telemetryLines(250)
		// Blank out 10 lines inside the last 200.
		for i := 240; i < 250; i++ {
			lines[i] = ""
		}
		writeTelemetry(t, dir, lines)
		got := getTelemetry(t, dir)
		if len(got) != 190 {
			t.Fatalf("want 190 (200 slots - 10 blanks), got %d", len(got))
		}
	})

	t.Run("3 MiB line does not drop later lines", func(t *testing.T) {
		dir := t.TempDir()
		lines := telemetryLines(10)
		lines = append(lines[:5], append([]string{bigLine("garbage", "")}, lines[5:]...)...)
		writeTelemetry(t, dir, lines)
		got := getTelemetry(t, dir)
		if len(got) != 10 {
			t.Fatalf("want 10, got %d", len(got))
		}
		var last struct{ N int }
		json.Unmarshal(got[len(got)-1], &last)
		if last.N != 9 {
			t.Errorf("last n = %d, want 9", last.N)
		}
	})
}

func TestScanEventsCostTokensBigLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	writeLines(t, path, []string{
		`{"Kind":"step","Cost":1.5,"Tokens":100}`,
		bigLine("garbage", ""),
		`{"Kind":"step","Cost":2.5,"Tokens":200}`,
		`{"Kind":"other","Cost":99,"Tokens":999}`,
	})
	cost, tokens := scanEventsCostTokens(path)
	if cost != 4.0 || tokens != 300 {
		t.Errorf("got cost=%v tokens=%d, want 4.0/300", cost, tokens)
	}
}

// writeOversizedLine writes a single line longer than jsonl.DefaultMaxLine
// (64 MiB) to path, surrounded by the given good lines. It streams the filler
// through a bufio.Writer so the test never holds 65 MiB in memory at once.
func writeOversizedLine(t *testing.T, path string, before, after []string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	defer f.Close()
	bw := bufio.NewWriterSize(f, 1<<20)
	for _, l := range before {
		if _, err := bw.WriteString(l + "\n"); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	// One line of 65 MiB of 'x' (invalid JSON, and over the 64 MiB limit).
	chunk := strings.Repeat("x", 1<<20)
	for i := 0; i < 65; i++ {
		if _, err := bw.WriteString(chunk); err != nil {
			t.Fatalf("write filler: %v", err)
		}
	}
	if _, err := bw.WriteString("\n"); err != nil {
		t.Fatalf("write newline: %v", err)
	}
	for _, l := range after {
		if _, err := bw.WriteString(l + "\n"); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
}

func TestHandleTelemetrySkippedHeader(t *testing.T) {
	if testing.Short() {
		t.Skip("writes a 65 MiB line")
	}
	dir := t.TempDir()
	writeTelemetry(t, dir, nil) // ensure the telemetry dir exists
	writeOversizedLine(t, filepath.Join(dir, "telemetry", "runs.jsonl"),
		[]string{`{"n":1}`}, []string{`{"n":2}`})

	server := New(dir)
	req := httptest.NewRequest("GET", "/api/telemetry", nil)
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Skipped-Lines"); got != "1" {
		t.Errorf("X-Skipped-Lines = %q, want 1", got)
	}
	var out []json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("want 2 records, got %d", len(out))
	}
}

func TestHandleRunSkippedAndTruncated(t *testing.T) {
	if testing.Short() {
		t.Skip("writes a 65 MiB line")
	}
	dir := t.TempDir()
	runDir := filepath.Join(dir, "runs", "run-big")
	if err := os.MkdirAll(runDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeOversizedLine(t, filepath.Join(runDir, "events.jsonl"),
		[]string{`{"n":1}`}, []string{`{"n":2}`})

	server := New(dir)
	req := httptest.NewRequest("GET", "/api/run?id=run-big", nil)
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var resp struct {
		Events       []json.RawMessage `json:"events"`
		SkippedLines int               `json:"skipped_lines"`
		Truncated    bool              `json:"truncated"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.SkippedLines != 1 {
		t.Errorf("skipped_lines = %d, want 1", resp.SkippedLines)
	}
	if resp.Truncated {
		t.Errorf("truncated = true, want false")
	}
	if len(resp.Events) != 2 {
		t.Fatalf("want 2 events, got %d", len(resp.Events))
	}
}

func TestHandleRunTruncatesAtCap(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "runs", "run-many")
	if err := os.MkdirAll(runDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	lines := make([]string, 5200)
	for i := range lines {
		lines[i] = fmt.Sprintf(`{"n":%d}`, i)
	}
	writeLines(t, filepath.Join(runDir, "events.jsonl"), lines)

	server := New(dir)
	req := httptest.NewRequest("GET", "/api/run?id=run-many", nil)
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var resp struct {
		Events       []json.RawMessage `json:"events"`
		SkippedLines int               `json:"skipped_lines"`
		Truncated    bool              `json:"truncated"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Events) != maxRunEvents {
		t.Errorf("events = %d, want %d", len(resp.Events), maxRunEvents)
	}
	if !resp.Truncated {
		t.Errorf("truncated = false, want true")
	}
	if resp.SkippedLines != 0 {
		t.Errorf("skipped_lines = %d, want 0", resp.SkippedLines)
	}
}
