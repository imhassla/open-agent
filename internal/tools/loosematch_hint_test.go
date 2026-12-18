package tools

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestLooseMatchHintDuplicateWords(t *testing.T) {
	const src = "if if if if if if\nif ready then run now\n"
	p := writeTemp(t, src)
	_, _, err := EditFilePreview(p, "if ready then run later", "changed", false)
	if err == nil || !strings.Contains(err.Error(), "closest line is 2: if ready then run now") {
		t.Fatalf("repeated words hid better match: %v", err)
	}
}

func TestLooseMatchHintUTF8(t *testing.T) {
	for _, tc := range []struct{ line, search string }{
		{"id " + strings.Repeat("界", 70) + " previous", "id " + strings.Repeat("界", 70) + " next"},
		{" " + strings.Repeat("界", 700), "\t" + strings.Repeat("界", 700)},
	} {
		p := writeTemp(t, tc.line+"\n")
		_, _, err := EditFilePreview(p, tc.search, "new", false)
		if err == nil || !utf8.ValidString(err.Error()) || !strings.Contains(err.Error(), "…") {
			t.Error("expected UTF-8 safe clipped edit hint")
		}
	}
}

func BenchmarkClosestLineHint(b *testing.B) {
	src := strings.Repeat("if if if if if if\n", 10000) + "if ready then run now\n"
	b.ReportAllocs()
	for b.Loop() {
		if closestLineHint(src, []string{"if ready then run later"}) == "" {
			b.Fatal("missing hint")
		}
	}
}
