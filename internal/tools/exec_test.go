package tools

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestBashExecOK(t *testing.T) {
	out, err := BashExec(context.Background(), "echo hello", 10)
	if err != nil {
		t.Fatal(err)
	}
	if out != "hello" {
		t.Fatalf("got %q", out)
	}
}

// TestBashExecTimeoutKillsBackgroundJobs guards against the "hang past
// timeout_sec" bug: a command that backgrounds a long job (`&`) exits its parent
// shell immediately, but the child inherits the output pipe and keeps it open.
// If the timeout only kills the top-level bash, CombinedOutput blocks until the
// leaked child dies on its own — far past the deadline. A correct timeout kills
// the whole process group.
func TestBashExecTimeoutKillsBackgroundJobs(t *testing.T) {
	start := time.Now()
	out, err := BashExec(context.Background(), "sleep 30 &", 1)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got err=%v out=%q", err, out)
	}
	if elapsed > 8*time.Second {
		t.Fatalf("timeout leaked a background job: took %s (want ~1-3s)", elapsed)
	}
}

func TestBashExecCap(t *testing.T) {
	out, err := BashExec(context.Background(), "yes x | head -c 200000", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > maxBashBytes+200 {
		t.Fatalf("output not capped: %d bytes", len(out))
	}
	if !strings.Contains(out, "capped") {
		t.Fatalf("missing cap marker (len=%d)", len(out))
	}
}

func TestBoundedCaptureRetainsHeadAndTail(t *testing.T) {
	input := strings.Repeat("a", maxBashBytes/2) + strings.Repeat("b", 200000) + strings.Repeat("c", maxBashBytes/2)
	var capture boundedCapture
	for len(input) > 0 {
		n := 997
		if n > len(input) {
			n = len(input)
		}
		_, _ = capture.Write([]byte(input[:n]))
		input = input[n:]
	}
	out := capture.String()
	if len(capture.head)+len(capture.tail) > maxBashBytes {
		t.Fatalf("retained too many bytes: %d", len(capture.head)+len(capture.tail))
	}
	if !strings.HasPrefix(out, strings.Repeat("a", 32)) || !strings.HasSuffix(out, strings.Repeat("c", 32)) {
		t.Fatalf("capture did not preserve head and tail")
	}
	if !strings.Contains(out, "capped") {
		t.Fatalf("missing cap marker")
	}
}

// BashExecStream tees live output to w AND returns the same captured result.
func TestBashExecStreamTees(t *testing.T) {
	var live strings.Builder
	out, err := BashExecStream(context.Background(), "printf 'line1\\nline2\\n'", 10, &live)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "line1") || !strings.Contains(out, "line2") {
		t.Fatalf("captured result missing output: %q", out)
	}
	if !strings.Contains(live.String(), "line1") || !strings.Contains(live.String(), "line2") {
		t.Fatalf("live writer missing output: %q", live.String())
	}
}

// Streaming honors the process-group timeout just like the buffered path.
func TestBashExecStreamTimeout(t *testing.T) {
	var live strings.Builder
	start := time.Now()
	_, err := BashExecStream(context.Background(), "sleep 30 &", 1, &live)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout, got %v", err)
	}
	if time.Since(start) > 8*time.Second {
		t.Fatalf("stream timeout leaked a background job: %s", time.Since(start))
	}
}

// Oversized output is capped exactly once, with the TRUE number of dropped bytes:
// finalizeResult re-runs capOutput, which must find nothing left to cap.
func TestBoundedCaptureReportsTrueCappedCount(t *testing.T) {
	var c boundedCapture
	chunk := strings.Repeat("x", 1000)
	for i := 0; i < 1000; i++ { // 1,000,000 bytes
		c.Write([]byte(chunk))
	}
	s := c.String()
	if len(s) > maxBashBytes {
		t.Fatalf("capture is %d bytes, must fit maxBashBytes (%d) so capOutput is a no-op", len(s), maxBashBytes)
	}
	if capOutput(s) != s {
		t.Error("capOutput re-capped an already bounded capture")
	}
	keep := maxBashBytes/2 - capReserve
	want := fmt.Sprintf("[%d bytes capped —", 1000000-2*keep)
	if !strings.Contains(s, want) {
		t.Errorf("marker missing %q", want)
	}
}
