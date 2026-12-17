package llm

import (
	"fmt"
	"strings"
	"testing"
)

func toolStream(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":%d,\"function\":{\"arguments\":\"%08d\"}}]}}]}\n\n", i%2, i)
	}
	return b.String() + "data: [DONE]\n\n"
}

func TestInterleavedToolArguments(t *testing.T) {
	r, _, err := new(Client).readStream(strings.NewReader(toolStream(4)), nil, ChatOptions{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := r.Message.ToolCalls
	if len(got) != 2 || got[0].Function.Arguments != "0000000000000002" || got[1].Function.Arguments != "0000000100000003" {
		t.Fatalf("wrong argument order %+v", got)
	}
}

func BenchmarkStreamToolArguments(b *testing.B) {
	s := toolStream(4096)
	c := new(Client)
	b.ReportAllocs()
	for b.Loop() {
		r, _, err := c.readStream(strings.NewReader(s), nil, ChatOptions{}, nil, nil)
		if err != nil || len(r.Message.ToolCalls[1].Function.Arguments) != 16384 {
			b.Fatal(err)
		}
	}
}
