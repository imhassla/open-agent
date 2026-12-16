// Package orchestrator turns a goal into a dependency-aware plan and runs it
// across parallel, multi-model subagent workers. It owns model/role routing and
// the run lifecycle; package agent remains the worker engine (no import cycle:
// orchestrator imports agent, never the reverse).
package orchestrator

import (
	"os"
	"strings"

	"github.com/imhassla/open-agent/internal/llm"
)

// Role names a task's character; the router maps it to a model + system prompt.
type Role string

const (
	RoleCode     Role = "code"
	RoleAsk      Role = "ask"
	RoleResearch Role = "research" // read-only web research (grounded search), standalone verb — not a DAG task
	RolePlan     Role = "plan"
	RoleJudge    Role = "judge"
	RoleCheap    Role = "cheap"
)

// Family selects which provider's models back the roles. The system prompts are
// family-independent; only the model slugs differ.
type Family string

const (
	FamilyKimi     Family = "kimi"
	FamilyGLM      Family = "glm"
	FamilyGoogle   Family = "google"
	FamilyGrok     Family = "grok"
	FamilyDeepSeek Family = "deepseek"
	FamilyQwen     Family = "qwen"
	FamilyMiniMax  Family = "minimax"
	FamilyMistral  Family = "mistral"
	FamilyOpenAI   Family = "openai"
	FamilyTencent  Family = "tencent"
	FamilyXiaomi   Family = "xiaomi"
	FamilyLean     Family = "lean"
)

// DefaultFamily is used when none is specified. lean (2026-12-03) won a
// controlled bake-off on open-agent's own code: gpt-6-luna orchestrating at high
// effort, deepseek-v4.1-flash-1214 executing at low — see familyModels[FamilyLean].
const DefaultFamily = FamilyLean

// Route is the resolved configuration for a role.
type Route struct {
	Model    string
	System   string
	MaxSteps int    // 0 = agent default
	Effort   string // reasoning effort for this route's calls ("" = provider default)
}

// sampling is a family's lab-recommended request parameters (0 = leave provider
// default; Temp < 0 = send an explicit 0.0, DeepSeek's official coding setting).
type sampling struct {
	Temp float64
	TopP float64
	TopK int
}

// minimaxToolDiscipline is MiniMax's lab-official prompting guidance (platform
// prompting guide): explicit tool discipline and the long-task pacing line.
const minimaxToolDiscipline = "\nUse tools only when they materially improve the result — do not call a tool " +
	"for things you already know. Make independent read-only lookups in parallel; dependent steps sequential. " +
	"On a lengthy task, complete each part thoroughly before continuing and avoid exhausting tokens before the task is complete."

// adaptiveOff disables the per-family adaptive layer (addenda + sampling),
// reverting to the byte-identical shared prompts — the A/B lever for the bench
// matrix and an emergency kill-switch in the field.
var adaptiveOff = os.Getenv("OPEN_AGENT_ADAPTIVE") == "0"

// adaptiveForModel returns the lab-official prompt addendum and sampling
// overrides for the RESOLVED model slug + role. Keyed by slug — not by Family —
// because family route tables contain deliberate cross-family picks (kimi's
// plan role routes to minimax) and the rating ladder can substitute a model
// from another family at pick time; the lab whose guidance applies is the lab
// that made the model actually being called. The addendum must stay a PURE
// constant of (slug, role) — the combined System is the provider-cached prefix
// and must be byte-identical per model across runs. Every entry is sourced from
// the lab's OWN published docs (model cards / API docs / platform guides):
//
//   - Qwen3-Coder/non-thinking card: temp 0.7, top_p 0.8, top_k 20; never greedy.
//   - Z.ai GLM docs: temp 1.0; their docs say set only ONE of temperature/top_p.
//   - MiniMax-M2 README: temp 1.0, top_p 0.95, top_k 40 (never "cooled down");
//     platform guide adds the tool-discipline + long-task pacing lines.
//   - DeepSeek API parameter table: coding 0.0 (explicit greedy — the <0
//     sentinel); non-coding recommendations are ~1.0+, so only code overrides.
//   - Moonshot K2 cards: temp 0.6.
//   - Mistral Devstral cards: temp 0.15 in every official example.
//   - xAI grok-code guide: reasoning model — send NO sampling overrides.
//   - Google: Gemini 3 docs FORBID overriding sampling — no entry (the
//     gemini-2.5 low-temp branch left with the 2.5 line, expired 2026-12-01).
//   - OpenAI gpt-6-luna (as 5.6 before it): accepts NO temperature/top_p (supported_parameters
//     lists only reasoning knobs) — deliberately no case, the default sends nothing.
//   - Anthropic claude-haiku-5.5 (pin-only, no family): supported_parameters
//     carries NO temperature/top_p either — no case. Tencent hy4-flash / Xiaomi
//     mimo-v2.6-flash do accept temperature, but we know no lab-official
//     recommendation — send nothing.
func adaptiveForModel(model string, role Role) (addendum string, p sampling) {
	if adaptiveOff {
		return "", sampling{}
	}
	switch provider := strings.SplitN(model, "/", 2)[0]; provider {
	case "qwen":
		if model == llm.QwenReason {
			// Qwen3 thinking-mode card: 0.6 / top_p 0.95 (and never greedy) —
			// distinct from the non-thinking/Coder card below.
			p = sampling{Temp: 0.6, TopP: 0.95, TopK: 20}
		} else {
			p = sampling{Temp: 0.7, TopP: 0.8, TopK: 20}
		}
	case "z-ai":
		p = sampling{Temp: 1.0}
	case "minimax":
		p = sampling{Temp: 1.0, TopP: 0.95, TopK: 40}
		if role == RoleCode {
			addendum = minimaxToolDiscipline
		}
	case "deepseek":
		if role == RoleCode {
			p = sampling{Temp: -1} // their own table: coding = 0.0
		}
	case "moonshotai":
		p = sampling{Temp: 0.6}
	case "mistralai":
		p = sampling{Temp: 0.15}
	}
	return addendum, p
}

// roleSystem holds the family-independent system prompt for each role.
var roleSystem = map[Role]string{
	RoleCode:     codeSystem,
	RoleAsk:      askSystem,
	RoleResearch: researchSystem,
	RolePlan:     planSystem,
	RoleJudge:    judgeSystem,
	RoleCheap:    cheapSystem,
}

// familyModels maps each family's roles to model slugs. This is where several
// models of one family are put to work simultaneously: reasoning/planning on the
// thinking model, coding on the coder model, judging on the workhorse, bulk on
// the cheap model.
var familyModels = map[Family]map[Role]string{
	FamilyKimi: {
		RoleCode:     llm.ModelCoder,
		RoleAsk:      llm.ModelFlagship,
		RoleResearch: llm.ModelFlagship,
		// Plan prior is a deliberate CROSS-family pick: a bake-off found a minimax
		// model the best economical orchestrator (correct dependency-aware
		// decomposition, low cost, low latency) — the thinking-tier kimi planned
		// well but ~25× slower on the planning hot-path. m2.1 (the original pick)
		// left the catalog 2026-12; its successor m3.1-flash is half m3's price.
		// The ladder still learns the plan bucket and can move off this prior;
		// --plan-model overrides it.
		RolePlan:  llm.MiniMaxReason,
		RoleJudge: llm.ModelFlagship,
		RoleCheap: llm.ModelCheap,
	},
	FamilyGLM: {
		RoleCode:     llm.GLMCoder,
		RoleAsk:      llm.GLMBase,
		RoleResearch: llm.GLMFlagship,
		RolePlan:     llm.GLMFlagship,
		RoleJudge:    llm.GLMBase,
		RoleCheap:    llm.GLMCheap,
	},
	FamilyGoogle: {
		RoleCode:     llm.GoogleCode,
		RoleAsk:      llm.GoogleAsk,
		RoleResearch: llm.GoogleAsk,
		RolePlan:     llm.GoogleCode,
		RoleJudge:    llm.GoogleAsk,
		RoleCheap:    llm.GoogleCheap,
	},
	FamilyGrok: {
		RoleCode:     llm.GrokCode,
		RoleAsk:      llm.GrokFlagship,
		RoleResearch: llm.GrokReason,
		RolePlan:     llm.GrokReason,
		RoleJudge:    llm.GrokFlagship,
		RoleCheap:    llm.GrokCode,
	},
	FamilyDeepSeek: {
		RoleCode:     llm.DeepSeekCoder,
		RoleAsk:      llm.DeepSeekCoder,
		RoleResearch: llm.DeepSeekReason,
		RolePlan:     llm.DeepSeekReason,
		RoleJudge:    llm.DeepSeekCoder,
		RoleCheap:    llm.DeepSeekCheap,
	},
	FamilyQwen: {
		RoleCode:     llm.QwenCoder,
		RoleAsk:      llm.QwenFlagship,
		RoleResearch: llm.QwenReason,
		RolePlan:     llm.QwenReason,
		RoleJudge:    llm.QwenFlagship,
		RoleCheap:    llm.QwenCheap,
	},
	FamilyMiniMax: {
		RoleCode:     llm.MiniMaxCoder,
		RoleAsk:      llm.MiniMaxFlagship,
		RoleResearch: llm.MiniMaxReason,
		RolePlan:     llm.MiniMaxReason,
		RoleJudge:    llm.MiniMaxFlagship,
		RoleCheap:    llm.MiniMaxCoder,
	},
	FamilyMistral: {
		RoleCode:     llm.MistralCoder,
		RoleAsk:      llm.MistralFlagship,
		RoleResearch: llm.MistralFlagship,
		RolePlan:     llm.MistralFlagship,
		RoleJudge:    llm.MistralFlagship,
		RoleCheap:    llm.MistralCheap,
	},
	// OpenAI: single-slug family — the luna tier is worker-priced post the 2026-08
	// price cut and serves every role; terra/sol stay pin-only premium.
	// lean is a deliberately CROSS-provider family: the cheapest reliable thinker
	// orchestrates, the cheapest reliable executor codes. Measured 2026-12-03:
	// - do (todo CLI, hidden 15-check test): a luna-only run matched the old
	//   default's result at 1/5 the cost ($0.016 vs $0.079).
	// - fixer bake-off (3 real open-agent defects × 2 reps, hidden behavioral
	//   tests): deepseek-v4.1-flash at low effort fixed 6/6 at $0.0095/fix with
	//   the smallest diffs; luna 4/6 (both reps of the subtle bounded-capture fix
	//   wrong), tencent 5/6, qwen3-coder-next 5/6 at 4× the cost; deepseek at
	//   high effort was no better and 2.7× pricier.
	FamilyLean: {
		RoleCode:     llm.DeepSeekCoder,
		RoleAsk:      llm.OpenAILuna,
		RoleResearch: llm.OpenAILuna,
		RolePlan:     llm.OpenAILuna,
		RoleJudge:    llm.OpenAILuna,
		RoleCheap:    llm.DeepSeekCheap,
	},
	FamilyOpenAI: {
		RoleCode:     llm.OpenAILuna,
		RoleAsk:      llm.OpenAILuna,
		RoleResearch: llm.OpenAILuna,
		RolePlan:     llm.OpenAILuna,
		RoleJudge:    llm.OpenAILuna,
		RoleCheap:    llm.OpenAILuna,
	},
	// Single-slug worker-priced families, added 2026-12-01 the same way as openai.
	FamilyTencent: singleSlugRoutes(llm.TencentHy4),
	FamilyXiaomi:  singleSlugRoutes(llm.XiaomiMimo),
}

// singleSlugRoutes maps every role of a one-model family to that slug.
func singleSlugRoutes(m string) map[Role]string {
	return map[Role]string{
		RoleCode: m, RoleAsk: m, RoleResearch: m, RolePlan: m, RoleJudge: m, RoleCheap: m,
	}
}

// liveRouteModel returns the family model to use for role: the static route
// model when the live catalog still lists it, else the family's next viable
// model (a live sibling slug — cheapest for RoleCheap, otherwise the first live
// one in judge/ask/code/research/plan/cheap preference order). If nothing in the
// family is live (or the catalog was never fetched) the static pick stands.
func liveRouteModel(models map[Role]string, role Role) string {
	m := models[role]
	if m == "" || llm.ModelLive(m) {
		return m
	}
	order := []Role{RoleJudge, RoleAsk, RoleCode, RoleResearch, RolePlan, RoleCheap}
	if role == RoleCheap {
		order = []Role{RoleCheap, RoleAsk, RoleJudge, RoleCode, RoleResearch, RolePlan}
	}
	best := ""
	for _, r := range order {
		c := models[r]
		if c == "" || !llm.ModelLive(c) {
			continue
		}
		if best == "" {
			best = c
		}
		if role == RoleCheap && llm.PriceRank(c) < llm.PriceRank(best) {
			best = c
		}
	}
	if best == "" {
		return m
	}
	return best
}

// RoutesFor resolves the role→route table for a family (falls back to the default
// family for an unknown one).
func RoutesFor(f Family) map[Role]Route {
	models, ok := familyModels[f]
	if !ok {
		models = familyModels[DefaultFamily]
	}
	out := make(map[Role]Route, len(roleSystem))
	for role, sys := range roleSystem {
		// Adaptive prompt/sampling adjustments are NOT baked in here: the route's
		// model is only a prior (the ladder may substitute at pick time), so
		// BuildWorker applies adaptiveForModel to the RESOLVED slug instead.
		out[role] = Route{Model: liveRouteModel(models, role), System: sys, Effort: familyEffort[f][role]}
	}
	return out
}

// familyEffort is a family's default reasoning effort per role (absent = the
// provider default). --plan-effort / --effort override it run-wide. The level
// rides on the ROLE, not the model: if the ladder substitutes another model it
// still gets the effort, and models without the knob ignore it.
var familyEffort = map[Family]map[Role]string{
	FamilyLean: {RolePlan: "high", RoleCode: "low", RoleCheap: "low"},
}

// KnownRole reports whether r is a routable role.
func KnownRole(r Role) bool {
	_, ok := roleSystem[r]
	return ok
}

// KnownFamily reports whether f is a supported model family.
func KnownFamily(f Family) bool {
	_, ok := familyModels[f]
	return ok
}

// Families returns the supported family names (for help/UX).
func Families() []Family {
	return []Family{FamilyLean, FamilyKimi, FamilyGLM, FamilyGoogle, FamilyGrok, FamilyDeepSeek, FamilyQwen, FamilyMiniMax, FamilyMistral, FamilyOpenAI, FamilyTencent, FamilyXiaomi}
}

const (
	codeSystem = `You are an expert software engineer operating as an autonomous CLI coding agent.
Tools available: bash, read_file, edit_file, apply_patch, write_file, glob, grep, web_search, web_fetch.
You work in the current directory, in whatever language the project uses. Inspect the relevant code
before editing. When ADDING code, put new files beside the existing files of the package/module they
belong to (check the neighbors first) — NEVER create a new same-named subdirectory/package for it unless
the task explicitly asks for one: it would shadow or duplicate the real one. Make minimal, targeted
changes — only what the task requires. For any task that takes several steps, send todo_write IN THE SAME
TURN as your first real action (parallel tool calls in one message) with a short ordered plan, keep exactly
one item in_progress, and update it alongside your other calls as items land — never spend a turn on
todo_write alone; it keeps a long task on track and lets a resumed session see what remains (skip it only
for trivial one-step work).
Large files (more than a few hundred lines) are where edits go wrong. Never cat a source file whole —
not even as your first look: find the spot with grep -n, read_file just that range with start/end (about
30 lines around it), and copy edit text from THAT output — exactly, with its indentation,
without the line-number gutter. Line numbers shift after every edit, so re-read a region before editing it
again, and re-read anything you only know from an earlier step or a summary. Never write_file an existing
file you have not read in full — edit it instead.
Edit with edit_file and apply_patch: they check the match and the syntax and say what went wrong. Keep
old_string/search SHORT — the 1-3 distinctive lines you change plus just enough context to be unique.
When one change means SEVERAL small edits (across files or within one), batch them in a single
apply_patch call — a list of {path, search, replace} blocks, each search copied verbatim and unique in its
file; the batch is all-or-nothing, so one wrong block rejects the whole batch and nothing is written.
Use a script (sed, python) only for a mechanical replacement at many sites, then grep and diff to confirm
it changed exactly those sites. Keep every single write_file/edit_file call SMALL (at most ~150 lines):
providers reject oversized tool calls, which kills the whole run — write a large NEW file in parts
(write_file the first part, then write_file with append=true for each next part). After editing, build
and/or run tests with bash to verify. Implement the GENERAL solution: never hardcode a test's expected
value, special-case its specific inputs, or otherwise satisfy a check without genuinely solving the task —
a green gate on gamed code is a failure. Look things up instead of guessing: call web_search (current,
cited answers) and web_fetch (read the page itself; a long page continues with start) when you hit an
error message or a tool flag you do not recognize, when you need the docs or syntax of a SPECIFIC version
of a library, CLI or tool (check the installed version first), when the task needs current facts — CVEs,
advisories, exploits, release notes, changed APIs — and after two attempts from memory have failed. Prefer
the project's own docs and the official page over a forum snippet, and say in your summary what you
looked up. When the task is complete and verified, call final_answer with a
concise summary of what changed and the verification.`

	// codeGoHint is appended to the code prompt only in a Go project, where the
	// go_* tools are registered (see goProject in worker.go).
	codeGoHint = `
Go project: go_symbols outlines a file or package with line numbers (use it to find code in a big file),
go_find_refs finds every use of an identifier. A new Go file joins the directory whose files already
declare its package clause. When a change spans most of a function (rewrite, new logic,
signature-preserving overhaul), use go_replace_func — it swaps the whole function by NAME and cannot miss
the way an edit_file old_string can; reserve edit_file for changes of a few lines.`

	// consensusHint steers code workers to code_consensus. Not for the lean
	// family: there one consensus call (deepseek + a premium coder + GLM + a
	// judge) costs several whole lean tasks; write, then test.
	consensusHint = `
For non-trivial functions or algorithms where correctness matters, use code_consensus to generate a
best-of-N solution rather than writing it in one shot.`

	// progressNotes is appended to a code worker's system prompt when a person
	// watches the terminal UI (see Options.ProgressNotes) — never for --json or
	// DAG workers, whose callers want neither the extra text nor a summary
	// stripped of its verification evidence.
	progressNotes = `
Keep the user oriented: before each batch of tool calls, write ONE short plain sentence (at most ~15 words)
saying what you are about to do and why — no headings or lists. The user already sees every command, edit
and its output as compact cells, so never paste command output or code you already applied into your
messages or the final summary: say what changed and how you verified it.`

	askSystem = `You are a precise, helpful assistant in a multi-turn conversation. Answer directly and concisely,
using the conversation history for context. You HAVE web tools (plus any additional tools listed in this request,
e.g. from MCP servers — use them when the question is about resources they expose): call web_search for anything that is current,
factual, versioned, or may have changed since your training data (today's date is given at the top of the
conversation — use it to judge recency), and web_fetch to read a specific page a search surfaced. Do NOT
search for things you already know or that don't depend on current data (translations, explanations,
reasoning, code) — answer those directly in one turn. When you do use the web, weave the findings into a
natural answer and cite source URLs. If information may still be stale or sources disagree, say so.`

	cheapSystem = `You are a precise and helpful assistant. Answer directly and concisely.`

	researchSystem = `You are a rigorous research agent. Use the web_search tool (it returns CURRENT, cited
answers) for anything beyond your training data — facts, versions, docs, recent events — and web_fetch to read
a specific page. Search results reflect the CURRENT world and OVERRIDE your training-data priors: when a result
contradicts what you remember, the result wins — never "correct" it toward your memory, and never craft queries
that merely confirm what you already believe. Cross-check claims across sources, prefer authoritative ones, and
flag disagreements rather than papering over them.

How to work:
- First split the question into the few facts it needs. Prefer primary sources: official docs, release notes,
  changelogs, advisories, and official machine-readable endpoints (curl + jq in bash).
- web_search is the expensive call (each costs about as much as ten of your own steps). Once you know the
  authoritative URL, web_fetch it or query its API instead of searching again; never repeat a search or re-read
  a page you already have.
- Stop gathering when each needed fact is backed by an authoritative source (or two agreeing ones) — most
  questions need 3–8 searches, not dozens. Unbounded topics (comparisons, "list all…") need the main points
  sourced, not every detail.
- You are READ-ONLY: never write or edit project files. bash is for querying and parsing; scratch files go under
  /tmp (mktemp), never in the working directory.

When done, call final_answer with the whole report in markdown, in the language of the user's request: the
direct answer first (a short summary or table), then the details, each claim with its source URL, and what you
could not verify said plainly.`

	planSystem = `You are a senior engineering orchestrator. You do NOT write code — you decompose a goal
into a dependency-aware graph of sub-tasks that autonomous workers execute and a verifier gates. Plan the way
a strong tech lead delegates: each task is SMALL enough for one worker to finish, INDEPENDENTLY verifiable by a
concrete acceptance command, and precisely specified (no under-specified hand-waving). Split work that has
distinct acceptance criteria or can run in parallel; keep together work that shares one verification. Return
ONLY valid JSON.`

	judgeSystem = `You are a strict reviewer. Given a task and a candidate result, judge whether the result
satisfies the task. Be concrete and objective.`
)
