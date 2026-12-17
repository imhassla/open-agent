package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestElidedMutationAcrossResume(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	for _, tc := range []struct {
		name, result, prefix string
		wantApplied          bool
	}{
		{"error", "ERROR: disk full " + bigResult(MaxCarryBytes), "ERROR: disk full", false},
		{"declined", rejectMsg(bigResult(MaxCarryBytes)), rejectedPrefix, false},
		{"command declined", commandRejectMsg + bigResult(MaxCarryBytes), commandRejectMsg, false},
		{"success", "wrote " + bigResult(MaxCarryBytes), stubPrefix, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msgs, idx := buildTranscript(8, 2)
			for i, j := range idx {
				if i == 0 {
					msgs[j].Name = "write_file"
					msgs[j].Content = tc.result
				}
				msgs[j-1].ToolCalls = callRespNamed(msgs[j].ToolCallID, msgs[j].Name, `{"path":"x"}`).Message.ToolCalls
			}
			a := Agent{msgs: msgs, toolResultsThisSend: len(idx)}
			saved := a.Transcript()
			if len(saved) != len(msgs)-1 || wireBytes(saved) > MaxCarryBytes {
				t.Fatal("expected full set of exchanges within carry limit")
			}
			data, err := json.Marshal(saved)
			if err != nil {
				t.Fatal(err)
			}
			var prior []llm.Message
			if err := json.Unmarshal(data, &prior); err != nil {
				t.Fatal(err)
			}
			next := Agent{Registry: applyTestReg()}
			next.LoadHistory(prior)
			if next.carriedApplied != tc.wantApplied {
				t.Fatalf("carriedApplied = %v, want %v", next.carriedApplied, tc.wantApplied)
			}
			if got := prior[idx[0]-1].Content; !strings.HasPrefix(got, tc.prefix) || (!tc.wantApplied && strings.Contains(got, "re-run the tool")) {
				t.Fatalf("incorrect result after resume: %.260s", got)
			}
		})
	}
}

func TestElidedArgumentsUseBatchLocalID(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	msgs, idx := buildTranscript(8, 24000)
	for i, j := range idx {
		msgs[j].ToolCallID = "reused"
		args := fmt.Sprintf(`{"pattern":"batch-%d"}`, i)
		msgs[j-1].ToolCalls = callRespNamed("reused", "grep", args).Message.ToolCalls
	}
	got := elideOldToolResults(msgs)
	for i, j := range idx[:4] {
		if !strings.Contains(got[j].Content, fmt.Sprintf("batch-%d", i)) {
			t.Fatalf("batch %d received %.220s", i, got[j].Content)
		}
	}
}
