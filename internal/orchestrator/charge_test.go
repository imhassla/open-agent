package orchestrator

import (
	"context"
	"sync"
	"testing"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/llm"
)

// collectEmitter records every emitted event so a test can assert on the
// charging/observability side effects of a model call. Safe for concurrent use
// (the planner fan-out emits from goroutines).
type collectEmitter struct {
	mu     sync.Mutex
	events []event.Event
}

func (c *collectEmitter) Emit(e event.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, e)
}

// byKind returns the recorded events of a given Kind (in emission order).
func (c *collectEmitter) byKind(kind string) []event.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []event.Event
	for _, e := range c.events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// seqDoer returns a scripted sequence of responses, one per Chat call, so a test
// can drive the invalid-JSON-then-valid repair path. The last response repeats
// once the script is exhausted.
type seqDoer struct {
	mu   sync.Mutex
	resp []*llm.Response
	i    int
}

func (s *seqDoer) next() *llm.Response {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.resp) == 0 {
		return &llm.Response{}
	}
	r := s.resp[s.i]
	if s.i < len(s.resp)-1 {
		s.i++
	}
	return r
}

func (s *seqDoer) Chat(context.Context, []llm.Message, llm.ChatOptions) (*llm.Response, error) {
	return s.next(), nil
}

func (s *seqDoer) ChatStream(context.Context, []llm.Message, llm.ChatOptions, llm.StreamHandler) (*llm.Response, error) {
	return s.next(), nil
}

func (s *seqDoer) Embed(context.Context, string, []string) ([][]float32, error) { return nil, nil }

// usageDoer returns one fixed response (with usage) for every Chat call.
type usageDoer struct{ resp *llm.Response }

func (u usageDoer) Chat(context.Context, []llm.Message, llm.ChatOptions) (*llm.Response, error) {
	return u.resp, nil
}

func (u usageDoer) ChatStream(context.Context, []llm.Message, llm.ChatOptions, llm.StreamHandler) (*llm.Response, error) {
	return u.resp, nil
}

func (usageDoer) Embed(context.Context, string, []string) ([][]float32, error) { return nil, nil }

const validPlanJSON = `{"goal":"g","tasks":[{"id":"t1","goal":"implement Reverse","role":"code","deps":[],"acceptance":"go test ./..."}]}`

func planResp(content string, u llm.Usage) *llm.Response {
	return &llm.Response{Message: llm.Message{Role: "assistant", Content: content}, Usage: u}
}

// TestMakePlanWithRouteChargesAndEmits: one planner call charges the budget and
// emits exactly one "llm" event carrying the phase, task id and token/cost split.
func TestMakePlanWithRouteChargesAndEmits(t *testing.T) {
	u := llm.Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120, Cost: 0.002}
	em := &collectEmitter{}
	bud := budget.New(0, 0, 0, 0)
	rt := Route{Model: "test/planner", System: "sys"}

	p, err := makePlanWithRoute(context.Background(), usageDoer{resp: planResp(validPlanJSON, u)}, rt, "g", bud, em, "plan", "", "g")
	if err != nil {
		t.Fatalf("makePlanWithRoute: %v", err)
	}
	if p == nil || len(p.Tasks) != 1 {
		t.Fatalf("unexpected plan: %+v", p)
	}

	evs := em.byKind("llm")
	if len(evs) != 1 {
		t.Fatalf("want exactly 1 llm event, got %d (%+v)", len(evs), evs)
	}
	e := evs[0]
	if e.Phase != "plan" {
		t.Errorf("Phase = %q, want plan", e.Phase)
	}
	if e.PromptTokens != 100 || e.CompletionTokens != 20 || e.Tokens != 120 {
		t.Errorf("token split = prompt %d completion %d total %d, want 100/20/120", e.PromptTokens, e.CompletionTokens, e.Tokens)
	}
	if e.Cost != 0.002 {
		t.Errorf("event Cost = %v, want 0.002", e.Cost)
	}
	if got := bud.CostUSD(); got != 0.002 {
		t.Errorf("budget CostUSD = %v, want 0.002", got)
	}
	if got := bud.PromptTokens(); got != 100 {
		t.Errorf("budget PromptTokens = %d, want 100", got)
	}
	if got := bud.CompletionTokens(); got != 20 {
		t.Errorf("budget CompletionTokens = %d, want 20", got)
	}
}

// TestMakePlanWithRouteRepairChargesBoth: an invalid first reply triggers the
// repair retry, so BOTH paid calls are charged and emitted.
func TestMakePlanWithRouteRepairChargesBoth(t *testing.T) {
	u1 := llm.Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120, Cost: 0.002}
	u2 := llm.Usage{PromptTokens: 50, CompletionTokens: 10, TotalTokens: 60, Cost: 0.001}
	em := &collectEmitter{}
	bud := budget.New(0, 0, 0, 0)
	rt := Route{Model: "test/planner", System: "sys"}
	doer := &seqDoer{resp: []*llm.Response{
		planResp("this is not json at all", u1),
		planResp(validPlanJSON, u2),
	}}

	if _, err := makePlanWithRoute(context.Background(), doer, rt, "g", bud, em, "plan", "", "g"); err != nil {
		t.Fatalf("makePlanWithRoute: %v", err)
	}
	evs := em.byKind("llm")
	if len(evs) != 2 {
		t.Fatalf("want 2 llm events (invalid + repair), got %d", len(evs))
	}
	if got := bud.CostUSD(); got != 0.003 {
		t.Errorf("budget CostUSD = %v, want 0.003 (sum of both calls)", got)
	}
	if got := bud.PromptTokens(); got != 150 {
		t.Errorf("budget PromptTokens = %d, want 150", got)
	}
	if got := bud.CompletionTokens(); got != 30 {
		t.Errorf("budget CompletionTokens = %d, want 30", got)
	}
}

// TestMakePlanWithRouteNilBudgetStillEmits: a nil budget must not panic and the
// call is still observable as an "llm" event.
func TestMakePlanWithRouteNilBudgetStillEmits(t *testing.T) {
	u := llm.Usage{PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10, Cost: 0.0001}
	em := &collectEmitter{}
	rt := Route{Model: "test/planner", System: "sys"}
	if _, err := makePlanWithRoute(context.Background(), usageDoer{resp: planResp(validPlanJSON, u)}, rt, "g", nil, em, "plan", "", "g"); err != nil {
		t.Fatalf("makePlanWithRoute with nil budget: %v", err)
	}
	evs := em.byKind("llm")
	if len(evs) != 1 {
		t.Fatalf("want 1 llm event with nil budget, got %d", len(evs))
	}
	if evs[0].Tokens != 10 || evs[0].Cost != 0.0001 {
		t.Errorf("event = %+v, want tokens 10 cost 0.0001", evs[0])
	}
}

// TestCriticJudgeEmitsEvent: the critic judge call is charged/emitted as a
// "critic" event carrying the task id.
func TestCriticJudgeEmitsEvent(t *testing.T) {
	em := &collectEmitter{}
	bud := budget.New(0, 0, 0, 0)
	v := CriticVerifier{
		Client:     usageDoer{resp: planResp(`{"pass": true, "feedback": ""}`, llm.Usage{PromptTokens: 40, CompletionTokens: 5, TotalTokens: 45, Cost: 0.0004})},
		JudgeModel: "test/judge",
		Budget:     bud,
		Emit:       em,
	}
	vd := v.Verify(context.Background(), Task{ID: "t7", Goal: "analyze X"}, Artifact{Content: "a thorough answer"})
	if !vd.Pass {
		t.Fatalf("judge said pass, verdict = %+v", vd)
	}
	evs := em.byKind("llm")
	if len(evs) != 1 {
		t.Fatalf("want 1 llm event, got %d", len(evs))
	}
	if evs[0].Phase != "critic" {
		t.Errorf("Phase = %q, want critic", evs[0].Phase)
	}
	if evs[0].TaskID != "t7" {
		t.Errorf("TaskID = %q, want t7", evs[0].TaskID)
	}
	if got := bud.CostUSD(); got != 0.0004 {
		t.Errorf("budget CostUSD = %v, want 0.0004", got)
	}
}

// TestClassifyIntentEmitsEvent: the ambiguous-input cheap call emits an "intent"
// event with the usage numbers and charges no budget (there is none to charge).
func TestClassifyIntentEmitsEvent(t *testing.T) {
	u := llm.Usage{PromptTokens: 30, CompletionTokens: 2, TotalTokens: 32, Cost: 0.0003}
	em := &collectEmitter{}
	d := &Deps{
		Client: usageDoer{resp: planResp("orchestrate", u)},
		Family: FamilyKimi,
		Routes: RoutesFor(FamilyKimi),
		Emit:   em,
	}
	// "the timeout handling" is a non-confident heuristic lean → the model is called.
	got, usage := ClassifyIntent(context.Background(), d, "the timeout handling", nil)
	if got != IntentOrchestrate {
		t.Errorf("intent = %s, want orchestrate", got)
	}
	if usage.TotalTokens != 32 || usage.Cost != 0.0003 {
		t.Errorf("returned usage = %+v, want the model's usage", usage)
	}
	evs := em.byKind("llm")
	if len(evs) != 1 {
		t.Fatalf("want 1 llm event, got %d", len(evs))
	}
	e := evs[0]
	if e.Phase != "intent" {
		t.Errorf("Phase = %q, want intent", e.Phase)
	}
	if e.PromptTokens != 30 || e.CompletionTokens != 2 || e.Tokens != 32 || e.Cost != 0.0003 {
		t.Errorf("event = %+v, want 30/2/32/0.0003", e)
	}
}

// TestDefaultReplannerChargesAndEmits: the replanner forwards the run budget into
// the planner call, so its spend is charged and tagged with the task id.
func TestDefaultReplannerChargesAndEmits(t *testing.T) {
	u := llm.Usage{PromptTokens: 80, CompletionTokens: 15, TotalTokens: 95, Cost: 0.0015}
	em := &collectEmitter{}
	d := testDeps(t, usageDoer{resp: planResp(validPlanJSON, u)})
	d.Emit = em
	bud := budget.New(0, 0, 0, 0)

	p, err := DefaultReplanner(context.Background(), d, Task{ID: "t3", Goal: "implement Reverse", Role: RoleCode}, "why", bud)
	if err != nil {
		t.Fatalf("DefaultReplanner: %v", err)
	}
	if p == nil || len(p.Tasks) == 0 {
		t.Fatalf("unexpected plan: %+v", p)
	}
	evs := em.byKind("llm")
	if len(evs) != 1 {
		t.Fatalf("want 1 llm event, got %d", len(evs))
	}
	if evs[0].Phase != "replan" {
		t.Errorf("Phase = %q, want replan", evs[0].Phase)
	}
	if evs[0].TaskID != "t3" {
		t.Errorf("TaskID = %q, want t3", evs[0].TaskID)
	}
	if got := bud.CostUSD(); got != 0.0015 {
		t.Errorf("budget CostUSD = %v, want 0.0015", got)
	}
	if got := bud.PromptTokens(); got != 80 {
		t.Errorf("budget PromptTokens = %d, want 80", got)
	}
}

// TestJudgePlansEmitsEvent: the cross-family tie-break judge is charged/emitted
// as a "plan-judge" event.
func TestJudgePlansEmitsEvent(t *testing.T) {
	em := &collectEmitter{}
	bud := budget.New(0, 0, 0, 0)
	d := testDeps(t, usageDoer{resp: planResp(`{"choice": 1}`, llm.Usage{PromptTokens: 60, CompletionTokens: 4, TotalTokens: 64, Cost: 0.0006})})
	d.Emit = em
	cands := []famPlan{
		{plan: &Plan{Goal: "g", Tasks: []Task{{ID: "t1", Goal: "a", Role: RoleCode, Acceptance: "go test ./..."}}}, fam: FamilyKimi},
		{plan: &Plan{Goal: "g", Tasks: []Task{{ID: "t1", Goal: "b", Role: RoleCode, Acceptance: "go test ./..."}}}, fam: FamilyGLM},
	}
	p := judgePlans(context.Background(), d, "g", "", cands, bud)
	if p == nil {
		t.Fatal("judgePlans returned nil (no independent judge available?)")
	}
	evs := em.byKind("llm")
	if len(evs) != 1 {
		t.Fatalf("want 1 llm event, got %d", len(evs))
	}
	if evs[0].Phase != "plan-judge" {
		t.Errorf("Phase = %q, want plan-judge", evs[0].Phase)
	}
	if got := bud.CostUSD(); got != 0.0006 {
		t.Errorf("budget CostUSD = %v, want 0.0006", got)
	}
}

// TestChargeLLMNonPositiveTotalFallsBack: a provider-reported non-positive total
// (e.g. a negative sentinel) must fall back to prompt+completion in the emitted
// event, exactly like Budget.ChargeUsage does, so the event and budget ledgers
// agree and phase summaries never subtract tokens.
func TestChargeLLMNonPositiveTotalFallsBack(t *testing.T) {
	for _, total := range []int{0, -1, -120} {
		em := &collectEmitter{}
		bud := budget.New(0, 0, 0, 0)
		u := llm.Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: total, Cost: 0.002}
		chargeLLM(em, bud, "plan", "t1", "test/planner", u)

		evs := em.byKind("llm")
		if len(evs) != 1 {
			t.Fatalf("total %d: want 1 llm event, got %d", total, len(evs))
		}
		if got := evs[0].Tokens; got != 120 {
			t.Errorf("total %d: event Tokens = %d, want 120 (prompt+completion fallback)", total, got)
		}
		if got := bud.Tokens(); got != 120 {
			t.Errorf("total %d: budget Tokens = %d, want 120", total, got)
		}
		if got := evs[0].Tokens; int64(got) != bud.Tokens() {
			t.Errorf("total %d: event Tokens %d disagrees with budget Tokens %d", total, got, bud.Tokens())
		}
	}
}
