package orchestrator

import (
	"context"
	"errors"
	"github.com/imhassla/open-agent/internal/event"
	"strings"
	"sync"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

// lintReplyDoer is a fake llm.Doer that replays a fixed sequence of reply contents
// (one per Chat call) and records every request it received. The last reply is
// repeated if Chat is called more times than there are replies.
type lintReplyDoer struct {
	mu       sync.Mutex
	replies  []string
	requests [][]llm.Message
}

func (d *lintReplyDoer) Chat(_ context.Context, msgs []llm.Message, _ llm.ChatOptions) (*llm.Response, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests = append(d.requests, msgs)
	i := len(d.requests) - 1
	if i >= len(d.replies) {
		i = len(d.replies) - 1
	}
	return &llm.Response{Message: llm.Message{Role: "assistant", Content: d.replies[i]}}, nil
}

func (d *lintReplyDoer) ChatStream(ctx context.Context, msgs []llm.Message, opt llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return d.Chat(ctx, msgs, opt)
}

func (d *lintReplyDoer) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, errors.New("lintReplyDoer: embeddings not supported")
}

func (d *lintReplyDoer) calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.requests)
}

// lastUserMessage returns the user-role content of the n-th (1-based) request.
func (d *lintReplyDoer) userMessage(n int) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if n < 1 || n > len(d.requests) {
		return ""
	}
	for _, m := range d.requests[n-1] {
		if m.Role == "user" {
			return m.Content
		}
	}
	return ""
}

// planJSON builds a one-code-task plan JSON with the given acceptance.
func planJSON(acceptance string) string {
	return `{"goal":"g","tasks":[{"id":"t1","goal":"implement the thing","role":"code","deps":[],"acceptance":` +
		jsonString(acceptance) + `}]}`
}

// jsonString quotes s as a JSON string literal (acceptances contain no escapes
// beyond quotes/backslashes in these tests).
func jsonString(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + r.Replace(s) + `"`
}

func testRoute() Route {
	return Route{Model: "test/planner", System: "you are a planner"}
}

// TestParsePlanRepairsAcceptanceSpacing: a glued command word is repaired before
// normalizeGoAcceptance, so the guessed sub-path is broadened to the whole module.
func TestParsePlanRepairsAcceptanceSpacing(t *testing.T) {
	p, err := parsePlan(planJSON("go build./... && go test./bench"), "g")
	if err != nil {
		t.Fatalf("parsePlan returned error: %v", err)
	}
	if p == nil {
		t.Fatal("parsePlan returned a nil plan")
	}
	const want = "go build ./... && go test ./..."
	if got := p.Tasks[0].Acceptance; got != want {
		t.Errorf("acceptance = %q, want %q", got, want)
	}
}

// TestParsePlanLintError: a vacuous acceptance yields a typed lint error AND a
// non-nil plan (so callers can retry or strip instead of losing the plan).
func TestParsePlanLintError(t *testing.T) {
	p, err := parsePlan(planJSON("go test ./... || true"), "g")
	if err == nil {
		t.Fatal("parsePlan should return a lint error for a vacuous acceptance")
	}
	if p == nil {
		t.Fatal("parsePlan must return the plan alongside a lint error")
	}
	var le *acceptanceLintError
	if !errors.As(err, &le) {
		t.Fatalf("error is %T, want *acceptanceLintError", err)
	}
	if len(le.Tasks) != 1 || le.Tasks[0] != 0 {
		t.Errorf("lint Tasks = %v, want [0]", le.Tasks)
	}
	if !strings.HasPrefix(err.Error(), "acceptance lint: ") {
		t.Errorf("error %q should start with %q", err.Error(), "acceptance lint: ")
	}
	if !strings.Contains(err.Error(), "task t1: ") {
		t.Errorf("error %q should name the offending task", err.Error())
	}
}

// TestParsePlanLintTable covers the lint/repair matrix through parsePlan.
func TestParsePlanLintTable(t *testing.T) {
	cases := []struct {
		name       string
		acceptance string
		wantErr    bool
		wantAcc    string
	}{
		{"repaired and normalized", "go build./... && go test./bench", false, "go build ./... && go test ./..."},
		{"already whole module", "go build ./... && go test ./...", false, "go build ./... && go test ./..."},
		{"vacuous", "go test ./... || true", true, "go test ./... || true"},
		{"empty acceptance", "", false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := parsePlan(planJSON(tc.acceptance), "g")
			if tc.wantErr {
				var le *acceptanceLintError
				if !errors.As(err, &le) {
					t.Fatalf("err = %v, want *acceptanceLintError", err)
				}
				if p == nil {
					t.Fatal("plan must be non-nil on a lint error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := p.Tasks[0].Acceptance; got != tc.wantAcc {
				t.Errorf("acceptance = %q, want %q", got, tc.wantAcc)
			}
		})
	}
}

// TestMakePlanWithRouteStripsOnSecondLintFailure: the fake returns the bad plan
// twice; the retry happens once, then the offending acceptance is stripped and
// the plan is returned with a nil error.
func TestMakePlanWithRouteStripsOnSecondLintFailure(t *testing.T) {
	bad := planJSON("go test ./... || true")
	d := &lintReplyDoer{replies: []string{bad, bad}}
	p, err := makePlanWithRoute(context.Background(), d, testRoute(), "g", nil, event.NopEmitter{}, "plan", "", "g")
	if err != nil {
		t.Fatalf("second lint failure must not be fatal, got %v", err)
	}
	if p == nil {
		t.Fatal("plan must be returned")
	}
	if got := p.Tasks[0].Acceptance; got != "" {
		t.Errorf("offending acceptance should be stripped, got %q", got)
	}
	if p.PlannerModel != testRoute().Model {
		t.Errorf("PlannerModel = %q, want %q", p.PlannerModel, testRoute().Model)
	}
	if n := d.calls(); n != 2 {
		t.Errorf("client calls = %d, want 2", n)
	}
	if msg := d.userMessage(2); !strings.Contains(msg, "acceptance lint: ") {
		t.Errorf("retry message should carry the lint error, got %q", msg)
	}
}

// TestMakePlanWithRouteRetrySucceeds: a bad first reply is repaired by the single
// retry, which returns the good plan.
func TestMakePlanWithRouteRetrySucceeds(t *testing.T) {
	good := planJSON("go build ./... && go test ./...")
	d := &lintReplyDoer{replies: []string{planJSON("go test ./... || true"), good}}
	p, err := makePlanWithRoute(context.Background(), d, testRoute(), "g", nil, event.NopEmitter{}, "plan", "", "g")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p == nil {
		t.Fatal("plan must be returned")
	}
	if got := p.Tasks[0].Acceptance; got != "go build ./... && go test ./..." {
		t.Errorf("acceptance = %q, want the good plan's acceptance", got)
	}
	if n := d.calls(); n != 2 {
		t.Errorf("client calls = %d, want 2", n)
	}
}

// TestMakePlanWithRouteGoodFirstReply: a valid first reply needs no retry.
func TestMakePlanWithRouteGoodFirstReply(t *testing.T) {
	d := &lintReplyDoer{replies: []string{planJSON("go build ./... && go test ./...")}}
	p, err := makePlanWithRoute(context.Background(), d, testRoute(), "g", nil, event.NopEmitter{}, "plan", "", "g")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p == nil {
		t.Fatal("plan must be returned")
	}
	if n := d.calls(); n != 1 {
		t.Errorf("client calls = %d, want 1", n)
	}
}

// TestMakePlanWithRouteNonLintSecondErrorStaysError: a second-attempt failure
// that is NOT a lint error must still be reported as an error.
func TestMakePlanWithRouteNonLintSecondErrorStaysError(t *testing.T) {
	d := &lintReplyDoer{replies: []string{"not json at all", "still not json"}}
	if _, err := makePlanWithRoute(context.Background(), d, testRoute(), "g", nil, event.NopEmitter{}, "plan", "", "g"); err == nil {
		t.Fatal("a non-lint second failure must stay an error")
	}
	if n := d.calls(); n != 2 {
		t.Errorf("client calls = %d, want 2", n)
	}
}

// TestStripBadAcceptances: only the flagged tasks lose their acceptance.
func TestStripBadAcceptances(t *testing.T) {
	p := &Plan{Goal: "g", Tasks: []Task{
		{ID: "t1", Goal: "a", Role: RoleCode, Acceptance: "go test ./... || true"},
		{ID: "t2", Goal: "b", Role: RoleCode, Acceptance: "go build ./... && go test ./..."},
	}}
	stripBadAcceptances(p, &acceptanceLintError{Issues: []string{"task t1: bad"}, Tasks: []int{0}})
	if p.Tasks[0].Acceptance != "" {
		t.Errorf("flagged acceptance should be cleared, got %q", p.Tasks[0].Acceptance)
	}
	if p.Tasks[1].Acceptance != "go build ./... && go test ./..." {
		t.Errorf("unflagged acceptance must be preserved, got %q", p.Tasks[1].Acceptance)
	}
	// Nil-safety.
	stripBadAcceptances(nil, &acceptanceLintError{Tasks: []int{0}})
	stripBadAcceptances(p, nil)
}
