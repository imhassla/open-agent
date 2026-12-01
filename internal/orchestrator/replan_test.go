package orchestrator

import "testing"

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
