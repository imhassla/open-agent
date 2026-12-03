package orchestrator

import (
	"context"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/budget"
)

func TestNestTaskIDs(t *testing.T) {
	sub := &Plan{Goal: "g", Tasks: []Task{
		{ID: "t1", Goal: "a", Role: RoleCode},
		{ID: "t2", Goal: "b", Role: RoleAsk, Deps: []string{"t1"}},
	}}
	nestTaskIDs(sub, "t4")
	if sub.Tasks[0].ID != "t4/t1" || sub.Tasks[1].ID != "t4/t2" || sub.Tasks[1].Deps[0] != "t4/t1" {
		t.Fatalf("ids/deps not nested: %+v", sub.Tasks)
	}
	if err := sub.Validate(); err != nil {
		t.Fatalf("nested plan must stay valid: %v", err)
	}
	if sub.Terminal() != "t4/t2" {
		t.Fatalf("terminal = %q", sub.Terminal())
	}
}

// noOpVerifier fails every attempt with the no-op gate's feedback.
type noOpVerifier struct{}

func (noOpVerifier) Verify(context.Context, Task, Artifact) Verdict {
	return Verdict{Pass: false, Gate: "no-op", Feedback: noChangeFeedback}
}

// TestNoReplanAfterNoOpFailure: a task that never wrote anything is not
// re-decomposed — the replanner must not be called.
func TestNoReplanAfterNoOpFailure(t *testing.T) {
	if !strings.HasPrefix(noChangeFeedback, noOpFailureMarker) {
		t.Fatal("noOpFailureMarker drifted from noChangeFeedback")
	}
	plan := &Plan{Goal: "g", Tasks: []Task{{ID: "a", Goal: "a", Role: RoleCode, Acceptance: "x"}}}
	runner := func(_ context.Context, _ *Deps, tk Task, _ map[string]Artifact, _ *budget.Budget) (Artifact, error) {
		return Artifact{TaskID: tk.ID, Content: "described, not applied"}, nil
	}
	replanned := false
	replanner := func(context.Context, *Deps, Task, string, *budget.Budget) (*Plan, error) {
		replanned = true
		return nil, nil
	}
	d := testDeps(t, &fakeDoer{})
	err := Run(context.Background(), d, plan, NewBlackboard(""), budget.New(0, 0, 0, 0), RunConfig{
		Concurrency: 1, Runner: runner, Verifier: noOpVerifier{}, VerifyRetries: 1, Replanner: replanner,
	})
	if err == nil {
		t.Fatal("a task that never wrote anything must fail")
	}
	if replanned {
		t.Fatal("replanner invoked after a no-op failure")
	}
}
