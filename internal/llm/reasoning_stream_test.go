package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReasoningInterleavedPayloads(t *testing.T) {
	var ra reasoningAcc
	for _, delta := range []string{
		`{"index":3,"type":"reasoning.text","id":"r","text":"α","summary":"one"}`,
		`{"index":0,"type":"reasoning.encrypted","data":"a"}`,
		`{"index":3,"text":"β","summary":" two"}`,
		`{"index":0,"data":"b","text":null}`,
		`{"index":3,"text":null,"signature":"late"}`,
		`{"index":3,"text":"γ","summary":"!"}`,
		`{"data":"c"}`,
		`{"type":"reasoning.text","id":"x","text":"left"}`,
		`{"type":"reasoning.text","id":"x","text":"+"}`,
		`{"text":"right"}`,
	} {
		ra.add(json.RawMessage(delta))
	}
	var msg Message
	ra.apply(&msg)
	var got []map[string]any
	if err := json.Unmarshal(msg.ReasoningDetails, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0]["text"] != "αβγ" || got[0]["summary"] != "one two!" ||
		got[0]["signature"] != "late" || got[1]["data"] != "abc" || got[2]["text"] != "left+right" {
		t.Fatalf("wrong payloads: %s", msg.ReasoningDetails)
	}
	if _, ok := got[1]["text"]; ok {
		t.Fatal("null delta created a text field")
	}
}

func BenchmarkReasoningStream(b *testing.B) {
	const fragments = 4096
	delta := json.RawMessage(`{"index":0,"text":"01234567"}`)
	want := strings.Repeat("01234567", fragments)
	b.ReportAllocs()
	for b.Loop() {
		var ra reasoningAcc
		for range fragments {
			ra.add(delta)
		}
		var msg Message
		ra.apply(&msg)
		if ra.blocks[0]["text"] != want || len(msg.ReasoningDetails) == 0 {
			b.Fatal("incomplete stream")
		}
	}
}
