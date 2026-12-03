package lineedit

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// History is the input history, persisted as JSON lines (one string per
// line, so multi-line inputs survive) and capped.
type History struct {
	mu      sync.Mutex
	path    string
	entries []string
	max     int
}

// maxPersisted keeps huge pastes out of the history file (they stay in
// memory for the session).
const maxPersisted = 4000

// OpenHistory loads path (missing = empty). An empty path keeps history in
// memory only.
func OpenHistory(path string, max int) *History {
	h := &History{path: path, max: max}
	if path == "" {
		return h
	}
	f, err := os.Open(path)
	if err != nil {
		return h
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		var s string
		if json.Unmarshal(sc.Bytes(), &s) == nil && s != "" {
			h.entries = append(h.entries, s)
		}
	}
	if len(h.entries) > max {
		h.entries = h.entries[len(h.entries)-max:]
	}
	return h
}

// Entries returns a snapshot, oldest first.
func (h *History) Entries() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.entries...)
}

// Add appends s (skipping an immediate repeat) and persists it.
func (h *History) Add(s string) { h.add(s, true) }

func (h *History) add(s string, persist bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := len(h.entries); n > 0 && h.entries[n-1] == s {
		return
	}
	h.entries = append(h.entries, s)
	if len(h.entries) > h.max {
		h.entries = h.entries[len(h.entries)-h.max:]
	}
	if !persist || h.path == "" || len(s) > maxPersisted {
		return
	}
	_ = os.MkdirAll(filepath.Dir(h.path), 0o755)
	f, err := os.OpenFile(h.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	if data, err := json.Marshal(s); err == nil {
		f.Write(append(data, '\n'))
	}
}
