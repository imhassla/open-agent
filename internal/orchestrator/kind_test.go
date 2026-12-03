package orchestrator

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRouteToPostChange pins the planner-declared kind routing rules.
func TestRouteToPostChange(t *testing.T) {
	cases := []struct {
		name  string
		task  Task
		goal  string
		class TaskClass
		want  bool
	}{
		{
			name:  "bugfix always strict even with kind=refactor",
			task:  Task{Role: RoleCode, Kind: KindRefactor},
			goal:  "refactor the parser",
			class: ClassBugfix,
			want:  false,
		},
		{
			name:  "injected acceptance routes to post-change",
			task:  Task{Role: RoleCode, AcceptanceInjected: true},
			goal:  "implement a new feature",
			class: ClassCodegen,
			want:  true,
		},
		{
			name:  "kind=behavior is strict even with refactor words",
			task:  Task{Role: RoleCode, Kind: KindBehavior},
			goal:  "refactor and optimize the cache",
			class: ClassRefactor,
			want:  false,
		},
		{
			name:  "kind=refactor routes to post-change",
			task:  Task{Role: RoleCode, Kind: KindRefactor},
			goal:  "Remove an unused helper layer",
			class: ClassCodegen,
			want:  true,
		},
		{
			name:  "kind=refactor with feature goal is strict (ambiguous)",
			task:  Task{Role: RoleCode, Kind: KindRefactor},
			goal:  "Implement a new flag for the CLI",
			class: ClassCodegen,
			want:  false,
		},
		{
			name:  "kind=refactor with 'add support' goal is strict",
			task:  Task{Role: RoleCode, Kind: "  REFACTOR "},
			goal:  "add support for YAML configs",
			class: ClassCodegen,
			want:  false,
		},
		{
			name:  "empty kind falls back to keyword predicate (refactor verb)",
			task:  Task{Role: RoleCode},
			goal:  "refactor Add for clarity",
			class: ClassCodegen,
			want:  true,
		},
		{
			name:  "empty kind falls back to keyword predicate (no refactor verb)",
			task:  Task{Role: RoleCode},
			goal:  "implement Mul",
			class: ClassCodegen,
			want:  false,
		},
		{
			name:  "unknown kind is treated as strict/legacy",
			task:  Task{Role: RoleCode, Kind: "bogus"},
			goal:  "implement Mul",
			class: ClassCodegen,
			want:  false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := routeToPostChange(c.task, c.goal, c.class); got != c.want {
				t.Errorf("routeToPostChange(%+v, %q, %q) = %v, want %v", c.task, c.goal, c.class, got, c.want)
			}
		})
	}
}

// TestKindRefactorSkipsTestDelta: a planner-declared refactor with a green suite and
// a code change but NO new test passes via post-change-only.
func TestKindRefactorSkipsTestDelta(t *testing.T) {
	dir := seedGoRepoAt(t, greenSeed())
	chdirTo(t, dir)
	writeRepoFile(t, dir, "m.go", "package rt\n\nfunc Add(a, b int) int { return b + a }\n") // behavior-preserving

	emit := &captureEmitter{}
	v := classRouted(dir, emit).Verify(context.Background(),
		Task{ID: "t", Role: RoleCode, Goal: "Remove an unused helper layer", Kind: KindRefactor,
			Acceptance: wholeSuite, Class: ClassCodegen}, Artifact{})
	if !v.Pass {
		t.Errorf("kind=refactor with no new test should PASS post-change-only, got %+v", v)
	}
	if v.Gate != "post-change-only" {
		t.Errorf("gate = %q, want post-change-only", v.Gate)
	}
	if got := emit.last(); got != "gate=post-change-only class=codegen kind=refactor" {
		t.Errorf("audit event = %q", got)
	}
}

// TestKindBehaviorRequiresTestDelta: the same repo change declared kind=behavior (or
// with an empty kind and a behavior goal) is NOT exempted — test-delta rejects it.
func TestKindBehaviorRequiresTestDelta(t *testing.T) {
	for _, c := range []struct {
		name string
		task Task
	}{
		{"kind=behavior", Task{ID: "t", Role: RoleCode, Goal: "tweak Add behavior", Kind: KindBehavior,
			Acceptance: wholeSuite, Class: ClassCodegen}},
		{"empty kind", Task{ID: "t", Role: RoleCode, Goal: "tweak Add behavior",
			Acceptance: wholeSuite, Class: ClassCodegen}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := seedGoRepoAt(t, greenSeed())
			chdirTo(t, dir)
			writeRepoFile(t, dir, "m.go", "package rt\n\nfunc Add(a, b int) int { return b + a }\n")

			emit := &captureEmitter{}
			v := classRouted(dir, emit).Verify(context.Background(), c.task, Artifact{})
			if v.Pass {
				t.Errorf("a behavior task with no new test must be REJECTED by test-delta, got %+v", v)
			}
			if v.Gate != "test-delta" {
				t.Errorf("gate = %q, want test-delta", v.Gate)
			}
		})
	}
}

// TestKindPlanJSONCompat: a plan JSON without "kind" loads with Kind=="" (legacy,
// strict), and normalizeKind canonicalizes case/whitespace and rejects junk.
func TestKindPlanJSONCompat(t *testing.T) {
	js := `{"goal":"g","tasks":[{"id":"t1","goal":"do it","role":"code","deps":[],"acceptance":"go test ./..."}]}`
	var p Plan
	if err := json.Unmarshal([]byte(js), &p); err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("legacy plan without kind must still validate: %v", err)
	}
	if p.Tasks[0].Kind != "" {
		t.Errorf("Kind = %q, want empty for a plan without the field", p.Tasks[0].Kind)
	}
	if got := normalizeKind("Refactor "); got != KindRefactor {
		t.Errorf("normalizeKind(%q) = %q, want %q", "Refactor ", got, KindRefactor)
	}
	if got := normalizeKind("bogus"); got != "" {
		t.Errorf("normalizeKind(%q) = %q, want empty", "bogus", got)
	}
	if got := normalizeKind(" Behavior"); got != KindBehavior {
		t.Errorf("normalizeKind(%q) = %q, want %q", " Behavior", got, KindBehavior)
	}
}

// TestRefactorWeakeningTestSuiteBlocked: a planner-declared refactor that DELETES
// an existing test (the suite still builds/greens) is BLOCKED by the refactor
// test-weakening guard, even though the post-change-only acceptance passes.
func TestRefactorWeakeningTestSuiteBlocked(t *testing.T) {
	dir := seedGoRepoAt(t, greenSeed())
	chdirTo(t, dir)
	writeRepoFile(t, dir, "m.go", "package rt\n\nfunc Add(a, b int) int { return b + a }\n") // behavior-preserving
	if err := os.Remove(filepath.Join(dir, "m_test.go")); err != nil {                       // deletes the existing test
		t.Fatal(err)
	}

	emit := &captureEmitter{}
	v := classRouted(dir, emit).Verify(context.Background(),
		Task{ID: "t", Role: RoleCode, Goal: "Remove unused helper layer", Kind: KindRefactor,
			Acceptance: wholeSuite, Class: ClassCodegen}, Artifact{})
	if v.Pass {
		t.Fatalf("a refactor that deletes an existing test must FAIL, got %+v", v)
	}
	if !strings.Contains(v.Feedback, "weakens the existing test suite") {
		t.Errorf("feedback should mention the weakened suite, got %q", v.Feedback)
	}
}
