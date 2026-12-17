package agent

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestPartialToolOutputUnicode(t *testing.T) {
	prefix := strings.Repeat("x", 3999)
	for _, content := range []string{"", "<think>checking</think>"} {
		a := &Agent{sendInput: "inspect", msgs: []llm.Message{{Role: "user", Content: "inspect"}, {Role: "assistant", Content: content}, {Role: "tool", Content: prefix + "Язык"}}}
		got, assistant := a.bestPartialAnswer()
		if assistant || !utf8.ValidString(got) || !strings.HasSuffix(got, prefix+"…") {
			t.Errorf("content=%q from assistant=%v answer bytes=%d valid=%v", content, assistant, len(got), utf8.ValidString(got))
		}
	}
}

func TestToolDigestUnicode(t *testing.T) {
	for _, r := range []string{"Я", "界", "🧪"} {
		for cut := 1; cut < len(r); cut++ {
			tail := strings.Repeat("x", 45-cut)
			path := "some/dir/" + r + tail
			if got := argDigest(fmt.Sprintf(`{"path":%q}`, path)); got != "path=…"+tail {
				t.Errorf("tail of %q: %q", path, got)
			}
			head := strings.Repeat("a", 160-cut)
			if got := truncate(head+r+"more", 160); got != head+"…" {
				t.Errorf("head cut into %q: %q", r, got[len(head):])
			}
		}
	}
}
