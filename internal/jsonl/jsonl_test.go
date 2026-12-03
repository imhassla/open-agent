package jsonl

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// collect runs ForEachLine over s and returns the delivered lines as strings.
func collect(t *testing.T, s string, maxLine int) ([]string, int, error) {
	t.Helper()
	var got []string
	skipped, err := ForEachLine(strings.NewReader(s), maxLine, func(line []byte) bool {
		got = append(got, string(line))
		return true
	})
	return got, skipped, err
}

func TestForEachLineNormalAndBlank(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "simple lines",
			in:   "a\nb\nc\n",
			want: []string{"a", "b", "c"},
		},
		{
			name: "blank lines preserved",
			in:   "a\n\nb\n\n\nc\n",
			want: []string{"a", "", "b", "", "", "c"},
		},
		{
			name: "leading blank line",
			in:   "\na\n",
			want: []string{"", "a"},
		},
		{
			name: "crlf stripped",
			in:   "a\r\nb\r\n",
			want: []string{"a", "b"},
		},
		{
			name: "crlf blank line",
			in:   "a\r\n\r\nb\r\n",
			want: []string{"a", "", "b"},
		},
		{
			name: "lone cr kept",
			in:   "a\rb\n",
			want: []string{"a\rb"},
		},
		{
			name: "empty input",
			in:   "",
			want: nil,
		},
		{
			name: "only newline",
			in:   "\n",
			want: []string{""},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, skipped, err := collect(t, tc.in, 0)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if skipped != 0 {
				t.Errorf("skipped = %d, want 0", skipped)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("lines = %q, want %q", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("line %d = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestForEachLineHugeLineDelivered(t *testing.T) {
	const size = 3 << 20 // 3 MiB, well past the 64 KiB reader window
	big := strings.Repeat("x", size)
	in := "a\n" + big + "\nb\n"

	got, skipped, err := collect(t, in, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if skipped != 0 {
		t.Errorf("skipped = %d, want 0", skipped)
	}
	if len(got) != 3 {
		t.Fatalf("got %d lines, want 3", len(got))
	}
	if got[0] != "a" || got[2] != "b" {
		t.Errorf("boundary lines = %q, %q; want \"a\", \"b\"", got[0], got[2])
	}
	if len(got[1]) != size {
		t.Fatalf("big line length = %d, want %d", len(got[1]), size)
	}
	if got[1] != big {
		t.Error("big line content corrupted")
	}
}

func TestForEachLineSkipsOversized(t *testing.T) {
	const maxLine = 1024
	big := strings.Repeat("y", 5000)

	t.Run("oversized in the middle", func(t *testing.T) {
		got, skipped, err := collect(t, "a\n"+big+"\nb\n", maxLine)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if skipped != 1 {
			t.Errorf("skipped = %d, want 1", skipped)
		}
		if len(got) != 2 || got[0] != "a" || got[1] != "b" {
			t.Errorf("lines = %q, want [\"a\" \"b\"]", got)
		}
	})

	t.Run("oversized last line without newline", func(t *testing.T) {
		got, skipped, err := collect(t, "a\n"+big, maxLine)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if skipped != 1 {
			t.Errorf("skipped = %d, want 1", skipped)
		}
		if len(got) != 1 || got[0] != "a" {
			t.Errorf("lines = %q, want [\"a\"]", got)
		}
	})

	t.Run("line exactly at the limit is kept", func(t *testing.T) {
		exact := strings.Repeat("z", maxLine)
		got, skipped, err := collect(t, exact+"\n", maxLine)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if skipped != 0 {
			t.Errorf("skipped = %d, want 0", skipped)
		}
		if len(got) != 1 || got[0] != exact {
			t.Errorf("line not delivered intact (len %d)", len(got))
		}
	})

	t.Run("default limit used when maxLine <= 0", func(t *testing.T) {
		got, skipped, err := collect(t, "a\nb\n", -1)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if skipped != 0 || len(got) != 2 {
			t.Errorf("skipped = %d, lines = %q; want 0, [\"a\" \"b\"]", skipped, got)
		}
	})
}

func TestForEachLineLastLineWithoutNewline(t *testing.T) {
	got, skipped, err := collect(t, "a\nb\nlast", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if skipped != 0 {
		t.Errorf("skipped = %d, want 0", skipped)
	}
	want := []string{"a", "b", "last"}
	if len(got) != len(want) {
		t.Fatalf("lines = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestForEachLineEarlyStop(t *testing.T) {
	calls := 0
	skipped, err := ForEachLine(strings.NewReader("a\nb\nc\n"), 0, func(line []byte) bool {
		calls++
		return false
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if skipped != 0 {
		t.Errorf("skipped = %d, want 0", skipped)
	}
	if calls != 1 {
		t.Errorf("fn called %d times, want 1", calls)
	}
}

// errBoom is the sentinel error returned by the failing reader.
var errBoom = errors.New("boom")

// failReader yields its payload once, then returns errBoom.
type failReader struct {
	payload []byte
	done    bool
}

func (f *failReader) Read(p []byte) (int, error) {
	if f.done {
		return 0, errBoom
	}
	f.done = true
	n := copy(p, f.payload)
	return n, nil
}

func TestForEachLineReadError(t *testing.T) {
	var got []string
	r := &failReader{payload: []byte("x\npartial")}
	skipped, err := ForEachLine(r, 0, func(line []byte) bool {
		got = append(got, string(line))
		return true
	})
	if !errors.Is(err, errBoom) {
		t.Fatalf("err = %v, want %v", err, errBoom)
	}
	if skipped != 0 {
		t.Errorf("skipped = %d, want 0", skipped)
	}
	if len(got) == 0 || got[0] != "x" {
		t.Fatalf("lines = %q, want first line \"x\"", got)
	}
}

func TestForEachLineStreamsIncrementally(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()

	release := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		if _, err := pw.Write([]byte("first\n")); err != nil {
			return
		}
		<-release
		_, _ = pw.Write([]byte("second\n"))
		_ = pw.Close()
	}()

	gotFirst := make(chan struct{}, 1)
	type result struct {
		lines   []string
		skipped int
		err     error
	}
	done := make(chan result, 1)
	go func() {
		var got []string
		skipped, err := ForEachLine(pr, 0, func(line []byte) bool {
			s := string(line)
			got = append(got, s)
			if s == "first" {
				select {
				case gotFirst <- struct{}{}:
				default:
				}
			}
			return true
		})
		done <- result{lines: got, skipped: skipped, err: err}
	}()

	// The first line must be observed before the writer is released; if
	// ForEachLine buffered the whole stream this would time out.
	select {
	case <-gotFirst:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("timed out waiting for the first line to be delivered")
	}

	close(release)
	<-writerDone

	var res result
	select {
	case res = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ForEachLine to finish")
	}
	if res.err != nil {
		t.Fatalf("unexpected error: %v", res.err)
	}
	if res.skipped != 0 {
		t.Errorf("skipped = %d, want 0", res.skipped)
	}
	want := []string{"first", "second"}
	if len(res.lines) != len(want) {
		t.Fatalf("lines = %q, want %q", res.lines, want)
	}
	for i := range want {
		if res.lines[i] != want[i] {
			t.Errorf("line %d = %q, want %q", i, res.lines[i], want[i])
		}
	}
}

func TestForEachLineReusesBuffer(t *testing.T) {
	// A long line forces the accumulation path; the buffer must be reused
	// rather than reallocated per line. We only assert correctness here and
	// that repeated long lines all arrive intact.
	long := bytes.Repeat([]byte("q"), 200<<10)
	var in bytes.Buffer
	for i := 0; i < 4; i++ {
		in.Write(long)
		in.WriteByte('\n')
	}
	count := 0
	skipped, err := ForEachLine(&in, 0, func(line []byte) bool {
		count++
		if len(line) != len(long) {
			t.Errorf("line %d length = %d, want %d", count, len(line), len(long))
		}
		return true
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if skipped != 0 {
		t.Errorf("skipped = %d, want 0", skipped)
	}
	if count != 4 {
		t.Errorf("count = %d, want 4", count)
	}
}
