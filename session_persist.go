package main

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/imhassla/open-agent/internal/llm"
)

// sessionStatePath is where the interactive session persists its transcript so a
// dialog can be resumed with --continue. It is PROJECT-LOCAL: `.open-agent/
// session.json` in the current working directory — so each project resumes its
// OWN dialog, and the session travels with the project (copy the dir to another
// machine to continue there). Global learning (memory/ratings/runs) stays in
// ~/.open-agent. Running from $HOME makes the two coincide.
func sessionStatePath() string {
	return filepath.Join(".open-agent", "session.json")
}

// sessionState is the persisted transcript plus the running spend, so a resumed
// session's /cost picks up where it left off.
type sessionState struct {
	History []llm.Message `json:"history"`
	Tokens  int           `json:"tokens"`
	Cost    float64       `json:"cost"`
	// Carry/CarryRole: the full transcript of a turn that was cut short, so a
	// --continue after a restart still resumes it without re-reading files.
	Carry     []llm.Message `json:"carry,omitempty"`
	CarryRole string        `json:"carry_role,omitempty"`
	// CarryReason is why that turn stopped (see agent.ContinuationNoteFor).
	CarryReason string `json:"carry_reason,omitempty"`
	// Goal is the request the carried work started from (session.goal).
	Goal string `json:"goal,omitempty"`
	// CarryModel is the model the carried turn ran on (session.carryModel).
	CarryModel string `json:"carry_model,omitempty"`
	// Settings are the session's /commands state, restored by --continue.
	Settings *sessionSettings `json:"settings,omitempty"`
}

// sessionSettings is what /auto|/manual, /code|/ask|/research, /model,
// /family, /route and /verbose changed. Absent in older session files.
type sessionSettings struct {
	Pin     string `json:"pin,omitempty"`
	Auto    bool   `json:"auto,omitempty"`
	Model   string `json:"model,omitempty"`
	Family  string `json:"family,omitempty"`
	NoRoute bool   `json:"no_route,omitempty"`
	Verbose bool   `json:"verbose,omitempty"`
}

// saveSession atomically writes the session transcript. Best-effort: a persist
// failure must never break the live session, so the error is returned for the
// caller to ignore (or log) rather than surfaced to the user mid-turn.
func saveSession(s *session) error {
	st := sessionState{History: s.history, Tokens: s.tokens, Cost: s.cost, Carry: s.carry, CarryRole: string(s.carryRole), CarryReason: s.carryReason, Goal: s.goal, CarryModel: s.carryModel,
		Settings: &sessionSettings{Pin: string(s.pin), Auto: !s.manual && stdinIsTTY(), Model: s.model, Verbose: s.render.Verbose()}}
	if s.deps != nil {
		st.Settings.Family, st.Settings.NoRoute = string(s.deps.Family), !s.deps.Routing
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	path := sessionStatePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	ignoreSessionFiles(filepath.Dir(path))
	// Multiple sessions can save in one checkout. Give each writer its own
	// private file in the target directory so only a complete transcript
	// becomes visible and the last successful rename wins.
	tmp, err := os.CreateTemp(filepath.Dir(path), "session.json.tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	closeErr := tmp.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), path)
}

// ignoreSessionFiles keeps the session transcript out of git: an untracked
// .open-agent/session.json made every clean repo look dirty after a session,
// so best-of-N refused to run ("requires a CLEAN git tree") and the "no file
// change" gate saw a change that wasn't the worker's. Only the session files
// are ignored — .open-agent/guardrails is project config meant to be committed.
// The file ignores itself, or it would be the new untracked change. An
// existing .gitignore is left alone.
func ignoreSessionFiles(dir string) {
	p := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(p); err == nil {
		return
	}
	_ = os.WriteFile(p, []byte("# open-agent session state (local, per checkout)\nsession.json\nsession.json.tmp\nsession.json.tmp-*\n.gitignore\n"), 0o644)
}

// loadSession restores a previously saved transcript ("" path = default). A
// missing file yields an empty state and no error — a first --continue is not an
// error, just an empty history. A state with an empty history is still loadable
// when it carries spend: /reset clears only the transcript and saves the
// unchanged totals, so --continue must restore that spend rather than zero it.
func loadSession() (sessionState, bool) {
	data, err := os.ReadFile(sessionStatePath())
	if err != nil {
		return sessionState{}, false
	}
	var st sessionState
	if json.Unmarshal(data, &st) != nil {
		return sessionState{}, false
	}
	return st, len(st.History) > 0 || st.Tokens != 0 || st.Cost != 0 || st.Settings != nil
}
