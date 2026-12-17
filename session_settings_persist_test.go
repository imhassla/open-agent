package main

import (
	"os"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
)

func TestSessionSettingsPreserveUnresumedDialog(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		resume        bool
		wantModel     string
	}{
		{"query", "/model", false, "original"},
		{"fresh override", "/model new", false, "original"},
		{"resumed override", "/model new", true, "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("HOME", t.TempDir())
			prev := &session{history: []llm.Message{{Role: "user", Content: "previous"}}, carry: []llm.Message{{Role: "user", Content: "unfinished"}}, carryRole: orchestrator.RoleCode, carryReason: "max_steps", model: "original", tokens: 50}
			if err := saveSession(prev); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("input", []byte(tc.command+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			in, err := os.Open("input")
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			before := os.Stdin
			os.Stdin = in
			defer func() { os.Stdin = before }()
			runSession(&orchestrator.Deps{}, options{cont: tc.resume, noStream: true}, "", "")
			st, ok := loadSession()
			if !ok || len(st.History) != 1 || st.History[0].Content != "previous" || len(st.Carry) != 1 || st.CarryReason != "max_steps" || st.Tokens != 50 || st.Settings == nil || st.Settings.Model != tc.wantModel {
				t.Fatalf("saved session after %s: %+v, settings %+v", tc.command, st, st.Settings)
			}
		})
	}
}
