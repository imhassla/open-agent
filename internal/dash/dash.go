package dash

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/imhassla/open-agent/internal/jsonl"
)

// maxRunEvents caps the number of accepted (valid JSON) events returned by
// /api/run so a pathological run cannot blow up the response.
const maxRunEvents = 5000

// Server manages the data directory for the dashboard.
// DataDir points to a directory shaped like ~/.open-agent (production)
// or a temp dir (tests). It directly contains subdirectories "runs" and "telemetry",
// and a file "ratings.json".
type Server struct {
	DataDir  string
	LadderFn func() any // optional; nil means /api/ladder returns []
	// EstimateFn projects a plan's cost from the current ladder ratings; when set,
	// /api/run includes an "estimate" field for the run's plan. nil = no estimate.
	EstimateFn func(planJSON []byte) any
}

// New creates a new Server instance with the provided data directory.
func New(dataDir string) *Server {
	return &Server{DataDir: dataDir}
}

// Handler returns an http.Handler that registers routes for the dashboard.
// The handler implements all API endpoints needed for the dashboard:
// - GET /api/runs: Lists runs with their aggregated metrics
// - GET /api/run?id=<id>: Returns a specific run with plan and events
// - GET /api/telemetry: Returns recent telemetry data
// - GET /api/ratings: Returns ratings data
// - GET /: Serves the embedded HTML UI
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Route for listing runs
	mux.HandleFunc("GET /api/runs", s.handleRuns)
	// Route for getting a specific run
	mux.HandleFunc("GET /api/run", s.handleRun)
	// Route for getting telemetry data
	mux.HandleFunc("GET /api/telemetry", s.handleTelemetry)
	// Route for getting ratings
	mux.HandleFunc("GET /api/ratings", s.handleRatings)
	// Route for getting ladder
	mux.HandleFunc("GET /api/ladder", s.handleLadder)
	// Route for scheduled jobs + their recent outcomes
	mux.HandleFunc("GET /api/schedule", s.handleSchedule)
	// Route for serving the UI
	mux.HandleFunc("GET /", s.handleIndex)

	return mux
}

// handleRuns implements GET /api/runs.
// Scans <DataDir>/runs/*/ subdirectories for plan.json and blackboard.json,
// aggregates metrics, and returns them sorted by run id (newest first).
func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	runsPath := filepath.Join(s.DataDir, "runs")
	entries, err := os.ReadDir(runsPath)
	if err != nil {
		if os.IsNotExist(err) {
			// No runs directory yet, return empty array
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte("[]"))
			return
		}
		http.Error(w, "Failed to read runs directory", http.StatusInternalServerError)
		return
	}

	var results = make([]RunInfo, 0)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		runID := entry.Name()
		runInfo, err := s.readRunInfo(runsPath, runID)
		if err != nil {
			// Skip only problematic runs, do not abort the whole request
			continue
		}
		results = append(results, runInfo)
	}

	// Sort by id descending (newest first)
	sort.Slice(results, func(i, j int) bool {
		return results[i].ID > results[j].ID
	})

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(results); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)
	}
}

// RunInfo contains the metadata about a single run extracted from plan.json and blackboard.json.
type RunInfo struct {
	ID     string  `json:"id"`
	Goal   string  `json:"goal"`
	Tasks  int     `json:"tasks"`
	Cost   float64 `json:"cost"`
	Tokens int     `json:"tokens"`
}

// readRunInfo extracts and aggregates run information from plan.json and blackboard.json.
func (s *Server) readRunInfo(runsPath, runID string) (RunInfo, error) {
	var result RunInfo
	result.ID = runID

	// Read plan.json
	planPath := filepath.Join(runsPath, runID, "plan.json")
	if data, err := os.ReadFile(planPath); err == nil {
		var plan struct {
			Goal  string `json:"goal"`
			Tasks []any  `json:"tasks"`
		}
		if json.Unmarshal(data, &plan) == nil {
			result.Goal = plan.Goal
			result.Tasks = len(plan.Tasks)
		}
	}

	// Read blackboard.json (do-runs carry per-task cost/tokens here).
	blackboardPath := filepath.Join(runsPath, runID, "blackboard.json")
	if data, err := os.ReadFile(blackboardPath); err == nil {
		var blackboard map[string]struct {
			Cost   float64 `json:"cost"`
			Tokens int     `json:"tokens"`
		}
		if json.Unmarshal(data, &blackboard) == nil {
			for _, entry := range blackboard {
				result.Cost += entry.Cost
				result.Tokens += entry.Tokens
			}
		}
	}

	// Fallback for one-shot / bench runs: they have no plan.json/blackboard.json,
	// only meta.json (goal/kind) + events.jsonl (per-step cost/tokens). Without
	// this they list with an empty goal and $0 — the CLI `runs` command already
	// reads both, so the dashboard must too.
	if result.Goal == "" {
		if data, err := os.ReadFile(filepath.Join(runsPath, runID, "meta.json")); err == nil {
			var meta struct {
				Goal string `json:"goal"`
				Kind string `json:"kind"`
			}
			if json.Unmarshal(data, &meta) == nil && meta.Goal != "" {
				result.Goal = "[" + meta.Kind + "] " + meta.Goal
				result.Tasks = 1
			}
		}
	}
	if result.Cost == 0 && result.Tokens == 0 {
		result.Cost, result.Tokens = scanEventsCostTokens(filepath.Join(runsPath, runID, "events.jsonl"))
	}

	return result, nil
}

// scanEventsCostTokens sums cost/tokens of every cost-bearing event ("step" worker
// steps and "llm" orchestrator/auxiliary calls) from a run's event trace — the
// cost source for one-shot/bench runs that have no blackboard.
func scanEventsCostTokens(path string) (float64, int) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	var cost float64
	var tokens int
	// Errors are ignored: a partial sum is still the best available answer.
	jsonl.ForEachLine(f, 0, func(line []byte) bool {
		var e struct {
			Kind   string  `json:"Kind"`
			Cost   float64 `json:"Cost"`
			Tokens int     `json:"Tokens"`
		}
		if json.Unmarshal(line, &e) == nil && (e.Kind == "step" || e.Kind == "llm") {
			cost += e.Cost
			tokens += e.Tokens
		}
		return true
	})
	return cost, tokens
}

// handleSchedule implements GET /api/schedule: the persisted jobs (verbatim
// schedule.json) plus, per job, the last few run-log lines so the dashboard can
// show recent outcomes without a second round-trip. Read-only, like every dash
// endpoint — it never mutates the store.
func (s *Server) handleSchedule(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var jobs json.RawMessage
	if data, err := os.ReadFile(filepath.Join(s.DataDir, "schedule.json")); err == nil {
		jobs = data
	} else {
		jobs = json.RawMessage("[]")
	}
	// Attach the last up-to-5 log lines per job id (best-effort).
	logs := map[string][]json.RawMessage{}
	logDir := filepath.Join(s.DataDir, "schedule-logs")
	if entries, err := os.ReadDir(logDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			id := strings.TrimSuffix(e.Name(), ".jsonl")
			logs[id] = tailJSONL(filepath.Join(logDir, e.Name()), 5)
		}
	}
	resp := struct {
		Jobs json.RawMessage              `json:"jobs"`
		Logs map[string][]json.RawMessage `json:"logs"`
	}{Jobs: jobs, Logs: logs}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)
	}
}

// tailJSONL returns the last n valid JSON lines of a file (best-effort, newest last).
func tailJSONL(path string, n int) []json.RawMessage {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if n <= 0 {
		return nil
	}
	// Sliding window of the last n valid entries: bounded memory regardless of
	// file size. The line slice handed to fn is reused, so copy before keeping.
	ring := make([]json.RawMessage, 0, n)
	jsonl.ForEachLine(f, 0, func(line []byte) bool {
		if strings.TrimSpace(string(line)) == "" {
			return true
		}
		var obj json.RawMessage
		if json.Unmarshal(line, &obj) != nil {
			return true
		}
		if len(ring) == n {
			copy(ring, ring[1:])
			ring = ring[:n-1]
		}
		ring = append(ring, obj)
		return true
	})
	if len(ring) == 0 {
		return nil // keep the old nil (JSON null) for an empty tail
	}
	return ring
}

// handleRun implements GET /api/run.
// Reads and returns a specific run's plan.json and events.jsonl.
func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	// Sanitize the ID to prevent directory traversal
	id := r.URL.Query().Get("id")
	safeID := filepath.Base(id)

	// Reject special path components that filepath.Base returns for empty or "." input
	// filepath.Base("") and filepath.Base(".") both return ".", which would make runPath
	// equal to the runs/ directory itself, bypassing the traversal check
	if safeID == "." || safeID == ".." || safeID == string(filepath.Separator) {
		http.Error(w, "invalid run id", http.StatusBadRequest)
		return
	}

	// Construct and validate the path
	runPath := filepath.Join(s.DataDir, "runs", safeID)
	if !strings.HasPrefix(filepath.Clean(runPath), filepath.Clean(filepath.Join(s.DataDir, "runs"))) {
		http.Error(w, "Invalid run ID", http.StatusBadRequest)
		return
	}

	// Check if the directory exists
	if info, err := os.Stat(runPath); err != nil || !info.IsDir() {
		http.Error(w, "Run not found", http.StatusNotFound)
		return
	}

	// Read plan.json if present
	planPath := filepath.Join(runPath, "plan.json")
	var planData json.RawMessage
	if data, err := os.ReadFile(planPath); err == nil {
		planData = data
	}

	// Read events.jsonl, streaming line by line so oversized lines are skipped
	// rather than buffered whole.
	eventsPath := filepath.Join(runPath, "events.jsonl")
	var events []json.RawMessage
	skipped := 0
	truncated := false
	if file, err := os.Open(eventsPath); err == nil {
		defer file.Close()
		skipped, _ = jsonl.ForEachLine(file, 0, func(line []byte) bool {
			trimmed := strings.TrimSpace(string(line))
			if trimmed == "" {
				return true
			}
			var obj json.RawMessage
			if json.Unmarshal([]byte(trimmed), &obj) != nil {
				return true
			}
			events = append(events, obj)
			if len(events) >= maxRunEvents {
				truncated = true
				return false
			}
			return true
		})
	}

	response := struct {
		Plan         *json.RawMessage  `json:"plan,omitempty"`
		Events       []json.RawMessage `json:"events,omitempty"`
		Estimate     any               `json:"estimate,omitempty"`
		SkippedLines int               `json:"skipped_lines,omitempty"`
		Truncated    bool              `json:"truncated,omitempty"`
	}{
		Plan:         &planData,
		Events:       events,
		SkippedLines: skipped,
		Truncated:    truncated,
	}
	if s.EstimateFn != nil && len(planData) > 0 {
		response.Estimate = s.EstimateFn(planData)
	}

	if len(events) == 0 {
		response.Events = []json.RawMessage{}
	}
	if len(planData) == 0 {
		response.Plan = nil
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)
	}
}

// handleTelemetry implements GET /api/telemetry.
// Returns the last 200 lines of <DataDir>/telemetry/runs.jsonl.
func (s *Server) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	telemetryPath := filepath.Join(s.DataDir, "telemetry")
	runsJSONLPath := filepath.Join(telemetryPath, "runs.jsonl")

	// Read all lines
	file, err := os.Open(runsJSONLPath)
	if err != nil {
		if os.IsNotExist(err) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte("[]"))
			return
		}
		http.Error(w, "Failed to read telemetry file", http.StatusInternalServerError)
		return
	}
	defer file.Close()

	// Keep a bounded sliding window of the last 200 raw lines (blank lines
	// included: they occupy a slot). The line slice handed to fn is reused, so
	// copy before keeping it.
	const maxLines = 200
	window := make([][]byte, 0, maxLines)
	skipped, err := jsonl.ForEachLine(file, 0, func(line []byte) bool {
		if len(window) == maxLines {
			copy(window, window[1:])
			window = window[:maxLines-1]
		}
		window = append(window, append([]byte(nil), line...))
		return true
	})
	if err != nil {
		http.Error(w, "Failed to read telemetry file", http.StatusInternalServerError)
		return
	}

	// Parse lines and collect valid JSON
	var result []json.RawMessage
	for _, raw := range window {
		line := strings.TrimSpace(string(raw))
		if line != "" {
			var obj json.RawMessage
			if json.Unmarshal([]byte(line), &obj) == nil {
				result = append(result, obj)
			}
		}
	}

	if skipped > 0 {
		w.Header().Set("X-Skipped-Lines", strconv.Itoa(skipped))
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(result); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)
	}
}

// handleRatings implements GET /api/ratings.
// Returns the ratings.json file content or {} if it doesn't exist.
func (s *Server) handleRatings(w http.ResponseWriter, r *http.Request) {
	ratingsPath := filepath.Join(s.DataDir, "ratings.json")
	data, err := os.ReadFile(ratingsPath)
	if err != nil {
		if os.IsNotExist(err) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte("{}"))
			return
		}
		http.Error(w, "Failed to read ratings file", http.StatusInternalServerError)
		return
	}

	// Validate it's valid JSON
	var dummy interface{}
	if json.Unmarshal(data, &dummy) != nil {
		http.Error(w, "Invalid JSON in ratings file", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// handleLadder implements GET /api/ladder.
// Returns s.LadderFn() JSON-encoded, or [] if LadderFn is nil.
func (s *Server) handleLadder(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.LadderFn == nil {
		w.Write([]byte("[]"))
		return
	}
	if err := json.NewEncoder(w).Encode(s.LadderFn()); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)
	}
}

// handleIndex implements GET /.
// Serves the embedded index.html with HTML content type.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	// Use the embedded index.html
	indexHTML := getIndexHTML()
	if indexHTML == "" {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("Index not found"))
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(indexHTML))
}

// getIndexHTML retrieves the embedded index.html content.
func getIndexHTML() string {
	// Return the embedded index.html
	return indexHTML
}

// indexHTML is embedded via go:embed directive.
//
//go:embed index.html
var indexHTML string
