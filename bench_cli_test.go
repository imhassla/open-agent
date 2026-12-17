package main

import (
	"context"
	"testing"

	"github.com/imhassla/open-agent/internal/orchestrator"
)

func TestBenchExitCode(t *testing.T) {
	for _, tc := range []struct {
		passed, expected int
		canceled         bool
		want             int
	}{{7, 7, false, 0}, {6, 7, false, 1}, {0, 7, false, 1}, {7, 7, true, 1}, {13, 14, false, 1}} {
		if got := benchExitCode(tc.passed, tc.expected, tc.canceled); got != tc.want {
			t.Errorf("%+v: got %d", tc, got)
		}
	}
}

func TestBenchCanceledAndInvalidFilter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for filter, want := range map[string]int{"": 1, "missing-fixture": 2} {
		if got := runBenchContext(ctx, &orchestrator.Deps{}, options{}, filter); got != want {
			t.Errorf("filter %q: got %d want %d", filter, got, want)
		}
	}
}
