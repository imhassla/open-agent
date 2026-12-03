package termwidth

import "testing"

func TestWidths(t *testing.T) {
	for s, want := range map[string]int{
		"abc": 3, "привет": 6, "日本": 4, "🚀": 2, "✅": 2, "⭐": 2, "😀": 2, "🦀": 2, "🫠": 2,
		"é": 1, "👨‍👩‍👧": 2, "❤️": 1, "\x1b": 0, "한국": 4,
	} {
		if got := String(s); got != want {
			t.Errorf("String(%q) = %d, want %d", s, got, want)
		}
	}
}
