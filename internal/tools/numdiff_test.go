package tools

import (
	"strings"
	"testing"
)

func TestNumberedDiff(t *testing.T) {
	before := "a\nb\nc\nd\ne\nf\ng\nh\n"
	after := "a\nb\nc\nd\nE\nf\ng\nh\n"
	body, add, rem := NumberedDiff(before, after)
	if add != 1 || rem != 1 {
		t.Fatalf("counts = +%d -%d, want +1 -1", add, rem)
	}
	want := "~\n 3 c\n 4 d\n-5 e\n+5 E\n 6 f\n 7 g\n~\n"
	if body != want {
		t.Fatalf("body =\n%s\nwant\n%s", body, want)
	}
	body, add, rem = NumberedDiff("", "x\ny\n")
	if add != 2 || rem != 0 || !strings.HasPrefix(body, "+1 x\n+2 y") {
		t.Fatalf("new file: +%d -%d\n%s", add, rem, body)
	}
}
