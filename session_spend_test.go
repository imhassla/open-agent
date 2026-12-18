package main

import (
	"io"

	"context"
	"fmt"
	"github.com/imhassla/open-agent/internal/ui"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

// spendModel reports a fixed usage on every call so a turn's/run's spend is
// observable, and answers planning/execution prompts plausibly.
type spendModel struct {
	tokens int
	cost   float64
}

func (d *spendModel) Chat(_ context.Context, msgs []llm.Message, opts llm.ChatOptions) (*llm.Response, error) {
	u := llm.Usage{TotalTokens: d.tokens, Cost: d.cost}
	if opts.JSONObject {
		if strings.Contains(msgs[0].Content, "strict, independent reviewer") {
			return &llm.Response{Message: llm.Message{Role: "assistant", Content: `{"pass":true}`}, Usage: u}, nil
		}
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: `{"goal":"g","tasks":[{"id":"answer","goal":"Answer the question","role":"ask","deps":[]}]}`}, Usage: u}, nil
	}
	return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Done."}, Usage: u}, nil
}
func (d *spendModel) ChatStream(ctx context.Context, m []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return d.Chat(ctx, m, o)
}
func (d *spendModel) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, fmt.Errorf("no embed")
}

// A successful conversational turn must persist its spend: the saved session
// (restored by --continue) and /cost must include the just-completed turn, not
// the pre-turn totals. Regression: foldHistory saved before the worker's
// tokens/cost were added.
func TestConversePersistsTurnSpend(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	model := &spendModel{tokens: 123, cost: 0.0123}
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true}}

	s.converse(context.Background(), orchestrator.RoleAsk, "hello")

	if s.tokens != 123 || s.cost != 0.0123 {
		t.Fatalf("in-memory spend = %d tok / %f, want 123 / 0.0123", s.tokens, s.cost)
	}
	st, ok := loadSession()
	if !ok {
		t.Fatal("session not saved")
	}
	if st.Tokens != s.tokens || st.Cost != s.cost {
		t.Fatalf("persisted spend = %d tok / %f, want %d / %f (turn spend lost on restart)",
			st.Tokens, st.Cost, s.tokens, s.cost)
	}
}

// An orchestrated run must persist its budget usage: the saved session must
// include the run's spend, not the pre-run totals. Regression: the budget was
// added in a defer that ran AFTER foldHistory saved the state.
func TestOrchestratePersistsRunSpend(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	model := &spendModel{tokens: 100, cost: 0.01}
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true, maxSteps: 20}, render: newTestUI(discardWriter{})}

	s.goal = "previous task"
	s.orchestrate(context.Background(), "Answer the question")
	if s.goal != "Answer the question" {
		t.Fatalf("stale goal after /do: %q", s.goal)
	}

	if s.tokens <= 0 || s.cost <= 0 {
		t.Fatalf("run spend not charged: %d tok / %f", s.tokens, s.cost)
	}
	st, ok := loadSession()
	if !ok {
		t.Fatal("session not saved")
	}
	if st.Tokens != s.tokens || st.Cost != s.cost {
		t.Fatalf("persisted spend = %d tok / %f, want %d / %f (run spend lost on restart)",
			st.Tokens, st.Cost, s.tokens, s.cost)
	}
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// /reset clears only the transcript; the running spend is kept and saved. A
// later --continue must therefore still load that state (and its totals) even
// though the history is empty. Regression: loadSession reported "no session"
// whenever History was empty, so the spend was silently discarded.
func TestResetKeepsSpendLoadable(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	model := &spendModel{tokens: 250, cost: 0.025}
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true}}

	s.converse(context.Background(), orchestrator.RoleAsk, "hello")
	s.slash("/reset")

	st, ok := loadSession()
	if !ok {
		t.Fatal("session with spend but empty history reported as missing")
	}
	if len(st.History) != 0 {
		t.Fatalf("reset left %d history message(s), want 0", len(st.History))
	}
	if st.Tokens != 250 || st.Cost != 0.025 {
		t.Fatalf("persisted spend after reset = %d tok / %f, want 250 / 0.025", st.Tokens, st.Cost)
	}
}

// newTestUI is a non-TTY presenter writing everything to w.
func newTestUI(w io.Writer) *ui.Presenter {
	return ui.New(ui.Options{Out: w, Err: w})
}

func TestInteractivePlanBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts options
		want float64
	}{
		{"default", options{}, 2},
		{"override", options{maxCostSet: true, maxCostUSD: 5}, 5},
		{"unlimited", options{maxCostSet: true}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("HOME", t.TempDir())
			s := session{opts: tc.opts}
			deps := &orchestrator.Deps{Client: &spendModel{}, PlanModel: llm.DeepSeekCoder, Tlog: telemetry.Open("t.jsonl")}
			_, _, _, _, bud, err := buildOrResumePlan(context.Background(), deps, "Answer the question", s.messageOptions(0))
			if err != nil {
				t.Fatal(err)
			}
			rem, bounded := bud.CostHeadroom()
			if bounded != (tc.want > 0) || (bounded && (rem+bud.CostUSD() != tc.want)) {
				t.Fatalf("remaining %v, spent %v, bounded %v", rem, bud.CostUSD(), bounded)
			}
		})
	}
}

func TestSessionSummaryRespectsMessageCap(t *testing.T) {
	for _, tc := range []struct {
		name         string
		charge, want float64
	}{
		{"exhausted", 2, 2},
		{"overspent", 2.1, 2.1},
		{"room", 0.25, 0.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("HOME", t.TempDir())
			d := &orchestrator.Deps{Client: &spendModel{tokens: 100, cost: tc.charge}, Tlog: telemetry.Open("log.jsonl")}
			s := &session{deps: d, opts: options{noStream: true}, history: bigHistory(11), cost: 3}
			request := strings.Repeat("x", 4200)
			s.converse(t.Context(), orchestrator.RoleCode, request)
			st, ok := loadSession()
			if !ok || historyChars(st.History) > historyBudget || len(st.History) < 2 || st.History[len(st.History)-2].Content != request {
				t.Fatal("expected persisted, bounded history containing the last turn")
			}
			if st.Cost != 3+tc.want || s.cost != st.Cost {
				t.Errorf("spent $%v on the turn including compaction, want $%v", st.Cost-3, tc.want)
			}
		})
	}
}
