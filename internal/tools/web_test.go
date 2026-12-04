package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A page longer than one call is read in parts: each cut names where the next
// part starts, and the parts join back into the whole text.
func TestFetchPageFromReadsInParts(t *testing.T) {
	words := make([]string, 300)
	for i := range words {
		words[i] = fmt.Sprintf("w%03dж", i)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "<html><script>x()</script><p>%s</p></html>", strings.Join(words, " "))
	}))
	defer srv.Close()
	want := strings.Join(words, " ")

	var got strings.Builder
	start := 0
	for range 20 {
		out, err := FetchPageFrom(context.Background(), srv.URL, start, 500)
		if err != nil {
			t.Fatal(err)
		}
		if i := strings.Index(out, "]\n"); start > 0 && strings.HasPrefix(out, "[characters") && i > 0 {
			out = out[i+2:]
		}
		if i := strings.Index(out, "\n…[truncated at character "); i >= 0 {
			var next, total int
			fmt.Sscanf(out[i:], "\n…[truncated at character %d of %d", &next, &total)
			got.WriteString(out[:i])
			start = next
			continue
		}
		got.WriteString(out)
		break
	}
	if got.String() != want {
		t.Fatalf("parts joined = %d chars, want the page's %d", len([]rune(got.String())), len([]rune(want)))
	}
	if out, _ := FetchPageFrom(context.Background(), srv.URL, 1<<20, 500); !strings.Contains(out, "past its end") {
		t.Fatalf("start past the end = %q", out)
	}
}
