package llm

import "testing"

func TestNormalizeFinishSeesNativeLength(t *testing.T) {
	for _, c := range []struct{ finish, native, want string }{
		{"tool_calls", "length", "length"}, // amazon/ergo-1.0, args cut to "{}"
		{"stop", "MAX_TOKENS", "length"},
		{"stop", "max_tokens", "length"},
		{"tool_calls", "completed", "tool_calls"},
		{"stop", "", "stop"},
	} {
		if got := normalizeFinish(c.finish, c.native); got != c.want {
			t.Errorf("normalizeFinish(%q, %q) = %q, want %q", c.finish, c.native, got, c.want)
		}
	}
}
