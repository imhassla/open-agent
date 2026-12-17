package main

import (
	"testing"

	"github.com/imhassla/open-agent/internal/lineedit"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

func TestSessionAutoContinueImageOnce(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	model := &readerModel{}
	s := &session{pin: orchestrator.RoleCode,
		deps:   &orchestrator.Deps{Client: model, Tlog: telemetry.Open("test.jsonl")},
		opts:   options{maxSteps: 1, noStream: true, autoCont: -1},
		images: []lineedit.Image{{MIME: "image/png", Data: []byte("image")}},
	}
	const prompt = "compare this screenshot to the project"
	s.turn(prompt)
	if len(model.calls) != 2 {
		t.Fatalf("got %d requests, want original and continuation", len(model.calls))
	}
	for i, msgs := range model.calls {
		count := 0
		for _, msg := range msgs {
			count += len(msg.Images)
			if len(msg.Images) > 0 && msg.Content != prompt {
				t.Errorf("request %d attached image to %q", i+1, msg.Content)
			}
		}
		if count != 1 {
			t.Errorf("request %d contains %d images, want 1", i+1, count)
		}
	}
}
