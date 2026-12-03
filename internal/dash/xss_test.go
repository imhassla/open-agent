package dash

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestRenderScheduleEscapesMarkup guards against stored XSS in the schedule
// table: values coming from schedule.json and the schedule logs (job id, task,
// last_note, log ts/note) must be rendered as TEXT, never parsed as markup.
//
// It extracts the dashboard's real <script> from the embedded index.html, runs
// it under a tiny DOM shim in node, feeds renderSchedule hostile values, and
// asserts that no element was created from the payloads while the raw strings
// survive as textContent.
func TestRenderScheduleEscapesMarkup(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	script := extractDashboardScript(t, indexHTML)
	if script == "" {
		t.Fatal("could not extract <script> from index.html")
	}

	harness := domShim + "\n" + script + "\n" + renderScheduleProbe
	dir := t.TempDir()
	jsPath := filepath.Join(dir, "probe.js")
	if err := os.WriteFile(jsPath, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := exec.Command(node, jsPath).CombinedOutput()
	if err != nil {
		t.Fatalf("node probe failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "PASS") {
		t.Fatalf("probe did not pass:\n%s", out)
	}
}

// TestRenderRunsEscapesMarkup guards against stored XSS in the runs table: run
// ids and goals come from run directories and plan/meta files, so they must be
// rendered as TEXT, never parsed as markup.
//
// It extracts the dashboard's real <script> from the embedded index.html, runs
// it under a tiny DOM shim in node, feeds renderRuns hostile values, and asserts
// that no element was created from the payloads while the raw strings survive
// as textContent (and the goal survives in the cell's title attribute).
func TestRenderRunsEscapesMarkup(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	script := extractDashboardScript(t, indexHTML)
	if script == "" {
		t.Fatal("could not extract <script> from index.html")
	}

	harness := domShim + "\n" + script + "\n" + renderRunsProbe
	dir := t.TempDir()
	jsPath := filepath.Join(dir, "probe.js")
	if err := os.WriteFile(jsPath, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := exec.Command(node, jsPath).CombinedOutput()
	if err != nil {
		t.Fatalf("node probe failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "PASS") {
		t.Fatalf("probe did not pass:\n%s", out)
	}
}

// extractDashboardScript returns the contents of the first <script> block.
func extractDashboardScript(t *testing.T, html string) string {
	t.Helper()
	open := strings.Index(html, "<script>")
	if open < 0 {
		return ""
	}
	open += len("<script>")
	close := strings.Index(html[open:], "</script>")
	if close < 0 {
		return ""
	}
	return html[open : open+close]
}

// domShim is a minimal DOM good enough for renderSchedule: elements with
// textContent/innerHTML/appendChild/classList/style/title/colSpan and a
// document that hands out the two elements renderSchedule looks up.
const domShim = `
class El {
  constructor(tag) {
    this.tagName = String(tag).toUpperCase();
    this.children = [];
    this._text = '';
    this._html = '';
    this._class = '';
    this.attrs = {};
    this.style = {};
    const set = new Set();
    this.classList = {
      add: (c) => set.add(c),
      remove: (c) => set.delete(c),
      toggle: (c) => (set.has(c) ? set.delete(c) : set.add(c)),
      contains: (c) => set.has(c),
    };
  }
  set className(v) { this._class = String(v); }
  get className() { return this._class; }
  set textContent(v) { this._text = String(v); this.children = []; this._html = ''; }
  get textContent() { return this._text + this.children.map((c) => c.textContent).join(''); }
  set innerHTML(v) { this._html = String(v); this.children = []; this._text = ''; }
  get innerHTML() { return this._html; }
  appendChild(c) { this.children.push(c); return c; }
  addEventListener() {}
  setAttribute(k, v) { this.attrs[k] = String(v); }
}
const _els = {
  'schedule-tbody': new El('tbody'),
  'schedule-container': new El('div'),
  'runs-tbody': new El('tbody'),
  'runs-container': new El('div'),
};
const document = {
  getElementById: (id) => _els[id] || new El('div'),
  createElement: (tag) => new El(tag),
  createTextNode: (t) => { const e = new El('#text'); e.textContent = t; return e; },
  querySelector: () => new El('div'),
  addEventListener: () => {},
};
`

// renderScheduleProbe feeds hostile schedule data through the real
// renderSchedule and verifies the payloads stayed inert text.
const renderScheduleProbe = `
const payloads = [
  '<img src=x onerror=alert(1)>',
  '<script>alert(2)</script>',
  '<b>note</b>',
  '<svg onload=alert(3)>',
];
const jobId = payloads[0];
const data = {
  jobs: [{
    id: jobId,
    task: payloads[1],
    last_note: payloads[2],
    last_ok: true,
    runs: 1,
    every: '6h',
  }],
  logs: { [jobId]: [{ ts: payloads[3], note: payloads[1], ok: false }] },
};

app.renderSchedule(data);

const tbody = _els['schedule-tbody'];
const forbidden = new Set(['SCRIPT', 'IMG', 'SVG', 'B']);
const bad = [];
(function walk(node) {
  if (forbidden.has(node.tagName)) bad.push(node.tagName);
  node.children.forEach(walk);
})(tbody);

if (bad.length) {
  console.log('FAIL: markup elements created from payloads: ' + bad.join(','));
  process.exit(1);
}

const text = tbody.textContent;
for (const p of payloads) {
  if (!text.includes(p)) {
    console.log('FAIL: payload not preserved as text: ' + p);
    process.exit(1);
  }
}
console.log('PASS');
`

// renderRunsProbe feeds hostile run data through the real renderRuns and
// verifies the payloads stayed inert text.
const renderRunsProbe = `
const payloads = [
  '<img src=x onerror=alert(1)>',
  '<script>alert(2)</script>',
  '<b>goal</b>',
  '<svg onload=alert(3)>',
];
const runId = payloads[0];
const goal = payloads[1] + payloads[2] + payloads[3];

app.cacheElements();
app.renderRuns([{
  id: runId,
  goal: goal,
  tasks: 3,
  tokens: 1234,
  cost: 0.5,
}]);

const tbody = _els['runs-tbody'];
const forbidden = new Set(['SCRIPT', 'IMG', 'SVG', 'B']);
const bad = [];
(function walk(node) {
  if (forbidden.has(node.tagName)) bad.push(node.tagName);
  node.children.forEach(walk);
})(tbody);

if (bad.length) {
  console.log('FAIL: markup elements created from payloads: ' + bad.join(','));
  process.exit(1);
}

const text = tbody.textContent;
if (!text.includes(runId)) {
  console.log('FAIL: run id not preserved as text: ' + runId);
  process.exit(1);
}

// The goal is truncated in the cell but must survive verbatim in the title.
const row = tbody.children[0];
const goalCell = row.children[1];
if (goalCell.title !== goal) {
  console.log('FAIL: goal title not set verbatim: ' + goalCell.title);
  process.exit(1);
}
console.log('PASS');
`

// TestRenderRunDetailsEscapesMarkup guards against stored XSS in the run detail
// panel: plan task fields (id/role/goal) and event fields (Kind/TaskID/Text/
// Model) come from persisted run data, so they must be rendered as TEXT, never
// parsed as markup.
//
// It extracts the dashboard's real <script> from the embedded index.html, runs
// it under a tiny DOM shim in node, feeds renderRunDetails hostile values, and
// asserts that no element was created from the payloads while the raw strings
// survive as textContent (and the goal survives in the cell's title attribute).
func TestRenderRunDetailsEscapesMarkup(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	script := extractDashboardScript(t, indexHTML)
	if script == "" {
		t.Fatal("could not extract <script> from index.html")
	}

	harness := domShim + "\n" + script + "\n" + renderRunDetailsProbe
	dir := t.TempDir()
	jsPath := filepath.Join(dir, "probe.js")
	if err := os.WriteFile(jsPath, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := exec.Command(node, jsPath).CombinedOutput()
	if err != nil {
		t.Fatalf("node probe failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "PASS") {
		t.Fatalf("probe did not pass:\n%s", out)
	}
}

// renderRunDetailsProbe feeds hostile plan/event data through the real
// renderRunDetails and verifies the payloads stayed inert text.
const renderRunDetailsProbe = `
const payloads = [
  '<img src=x onerror=alert(1)>',
  '<script>alert(2)</script>',
  '<b>goal</b>',
  '<svg onload=alert(3)>',
];
const goal = payloads[1] + payloads[2] + payloads[3];
const data = {
  plan: { tasks: [{ id: payloads[0], role: payloads[1], goal: goal }] },
  events: [
    { Kind: 'task', TaskID: payloads[0], Text: payloads[1], Model: payloads[2] },
    { Kind: 'step', Model: payloads[3], Tokens: 10, Cost: 0.1, Text: payloads[0] },
    { Kind: payloads[3], Text: payloads[1] },
  ],
};

app.cacheElements();
app.elements.detailTasksContainer = new El('div');
app.elements.detailTimelineContainer = new El('div');
app.elements.detailModelSummaryBody = new El('tbody');
app.elements.detailStatus = new El('span');
app.elements.detailCost = new El('span');

app.renderRunDetails(data, 'run-1');

const roots = [
  app.elements.detailTasksContainer,
  app.elements.detailTimelineContainer,
  app.elements.detailModelSummaryBody,
];
const forbidden = new Set(['SCRIPT', 'IMG', 'SVG', 'B']);
const bad = [];
for (const root of roots) {
  (function walk(node) {
    if (forbidden.has(node.tagName)) bad.push(node.tagName);
    node.children.forEach(walk);
  })(root);
}
if (bad.length) {
  console.log('FAIL: markup elements created from payloads: ' + bad.join(','));
  process.exit(1);
}

const text = roots.map((r) => r.textContent).join('\n');
for (const p of payloads) {
  if (!text.includes(p)) {
    console.log('FAIL: payload not preserved as text: ' + p);
    process.exit(1);
  }
}

// The task goal must survive verbatim in the title attribute.
const goalSpan = app.elements.detailTasksContainer.children[0].children[2];
if (goalSpan.title !== goal) {
  console.log('FAIL: task goal title not set verbatim: ' + goalSpan.title);
  process.exit(1);
}
console.log('PASS');
`
