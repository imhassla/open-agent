# Recipe: an MCP server in a container — pdfcraft-cli

A worked, verified example of giving open-agent workers a capability through an
external MCP server that runs in Docker: [pdfcraft](https://github.com/storytold/pdfcraft),
a pure-Rust PDF engine whose `pdfcraft-cli mcp` exposes 170 tools (read, search, split,
combine, author text/images, headers/footers, forms, export). Workers can then **read PDFs
and create styled PDFs** without any PDF code in this repo.

Everything below was run end to end on 2026-10-15; the numbers are real. The images were
rebuilt on 2026-12-01 against the pinned release tags (pdfcraft v0.23.1, vectorcraft v0.25.1,
wordcraft v0.19.1, gridcraft v0.20.0, deckcraft v0.20.0, designcraft v0.22.0) and the two
skill scenarios re-run; see "2026-12 refresh" at the end of section 4. Since the 2026-10
releases the servers **reject unknown argument names** with -32602.

## 1. Build the image

```sh
docker build -t pdfcraft-cli:v0.23.1 -f docs/examples/pdfcraft/Dockerfile docs/examples/pdfcraft
docker tag pdfcraft-cli:v0.23.1 pdfcraft-cli:local   # what mcp.json references
```

[`examples/pdfcraft/Dockerfile`](examples/pdfcraft/Dockerfile) clones the repo itself, pinned
to `PDFCRAFT_REF` (default `v0.23.1`; `--build-arg PDFCRAFT_REF=main` to track upstream) —
~5 min, 228 MB. Its two comments (`CARGO_BUILD_JOBS=4`, trixie runtime) each cost a failed build to learn.

Sanity check without any agent:

```sh
docker run --rm -v "$PWD:/work" pdfcraft-cli:local info report.pdf
docker run --rm -v "$PWD:/work" pdfcraft-cli:local text report.pdf --page 2
```

## 2. Wire it as an MCP server

Copy [`examples/pdfcraft/mcp.json`](examples/pdfcraft/mcp.json) to your project as
`.mcp.json` and set the absolute project path in the `-v` mount. Two flags matter:

- `--compact` — advertises 17 core tools (~3.6k tokens) plus `tool_search`/`tool_call`
  meta tools instead of all 170 (~36k tokens). Cheap workers need this.
- `--root /work` — pdfcraft's own confinement: reads and writes stay inside the mount.

Because the server is a fresh `docker run -i` per open-agent process, each worker (and each
best-of-N candidate, which forwards `--mcp`) gets its own instance; stdin EOF stops it.

```sh
open-agent ask --json --mcp .mcp.json --max-cost 0.02 \
  "Using the pdfcraft MCP tools, open report.pdf and give me the headcount on page 2"
```

A worker calls `pdfcraft__doc_open(path=report.pdf)` → `pdfcraft__text_extract` and answers
from the PDF. Reading runs cost $0.002–0.005 with kimi/minimax/deepseek.

## 3. Create styled PDFs — use a skill, not discovery

Authoring works (`doc_create` → `page_add_text` with font/size/bold/color/align/width →
`doc_header_footer` → `doc_save` → `doc_export_images`), but a worker that has to *discover*
those schemas over 170 tools burns its whole run: glm-5.3 spent 11 steps and $0.065 on
`tool_search` alone and created nothing.

The fix is a local skill that carries the recipe and schemas:
[`examples/pdfcraft/skills/pdf-author/SKILL.md`](examples/pdfcraft/skills/pdf-author/SKILL.md).
Copy it to `.agents/skills/pdf-author/SKILL.md` in your project and invoke it:

```sh
open-agent code --json --mcp .mcp.json -f deepseek --max-cost 0.10 \
  "Use /pdf-author to create brief.pdf: title 'Quarterly Brief' 24pt bold #1F3A93 centered, \
   subtitle 12pt gray, a body paragraph 11pt, footer 'Confidential' small gray; \
   export page 1 as PNG into ./preview"
```

Same task, same skill, every family (PDF + PNG preview + extracted text verified):

| model | steps | cost | result |
|---|---|---|---|
| deepseek-v4-flash | 18 | $0.005 | ✅ |
| glm-5.3-flash (`-m z-ai/glm-5.3-flash`) | 15 | $0.012 | ✅ |
| gpt-5.6-luna | 27 | $0.012 | ✅ |
| qwen3-coder-next | 18 | $0.025 | ✅ |
| kimi-k2.7-code | 7 | $0.040 | ✅ (fewest steps, priciest per step) |
| glm-5.3 | 15 | $0.069 | ✅ — same steps as its flash sibling at 5.6× the price |
| minimax-m3 | 30 (cap) | $0.038 | ❌ saved an empty document, then wandered |

_Measured 2026-10/11. gpt-5.6-luna has since been replaced by gpt-6-luna and deepseek-v4-flash by deepseek-v4.1-flash in the default routes; minimax-m2.1 left the OpenRouter catalog (2026-12)._

Takeaways: pick a cheap, disciplined tool-driver (deepseek-v4-flash, glm-5.3-flash) for
mechanical MCP work and keep the frontier coders for hard code; the skill is worth ~12× in
cost on every model. Larger documents need more steps — budget 3–4 calls per page and raise
`--steps` accordingly (the per-worker default is 50).

### Research → PDF in one `do`

The end-to-end case — find things out on the web, then write them up as a document:

```sh
open-agent do --json --max-cost 0.30 --mcp .mcp.json --mcp-servers pdfcraft \
  "Research on the web the current state of MCP in 2026: ... Then write the findings as a
   1-2 page PDF brief at mcp-brief.pdf using the pdfcraft MCP tools per the /pdf-author
   skill: title, 4 sections, a Sources section, footer with page numbers; export a PNG preview."
```

`do` plans two tasks: `t1 research` (web_search + web_fetch; the router picked minimax-m2.1, since removed)
and `t2 code` depending on it (gpt-5.6-luna / deepseek-v4-flash), which reads t1's findings
as an artifact and drives pdfcraft through the skill. Final shape after three iterations on
the skill: **27 steps, $0.040, 2 min 24 s**, a two-page brief with real sources and a
`Page 1 of 2` footer, zero tool errors. What the iterations fixed, all in the skill text:
a running-y rule with a height formula (the first draft left a third of page 1 blank),
sources as one block joined with `\n` (they had wrapped into a jumble), the exact
page-number tokens (`<<Page 1 of n>>` — luna had invented `(page)` and added a second
footer on top), and `page_insert_blank` for adding a page.

## 4. More than one Craft app in one image

pdfcraft is one of storytold's **Craft Apps** — a suite of pure-Rust clean-room editors
(photocraft, wordcraft, gridcraft, deckcraft, vectorcraft, designcraft, cadcraft, …) and
every one ships an `apps/<name>-cli` with an `mcp` subcommand and the same read/write-root
confinement. [`examples/craft-tools/`](examples/craft-tools/) builds **pdfcraft + vectorcraft
into one image** (`Dockerfile`; refs default to pdfcraft v0.23.1 / vectorcraft v0.25.1), and
`Dockerfile.multi` builds any list of apps at their release tags (`CRAFT_REF_<app>` build args
override) — verified with six:

```sh
docker build -t craft-tools:2026-12 -f Dockerfile.multi \
  --build-arg CRAFT_APPS="pdfcraft vectorcraft wordcraft gridcraft deckcraft designcraft" .
docker tag craft-tools:2026-12 craft-tools:local   # what mcp.json references
# 2026-12-01: ~25 min on a 10-CPU / 8 GB Docker Desktop VM, 680 MB (2026-10 main build: ~10 min, 450 MB)
```

`mcp.json` wires all six from that image. What each server costs a worker per request
(tool definitions ride every call) and how it confines files:

| server | flags | tools | ≈ tokens | confinement |
|---|---|---|---|---|
| pdfcraft | `mcp --compact --root /work` | 17 (+170 via `tool_call`) | 3.6k | `--root` |
| vectorcraft | `mcp --headless --automation-read-root /work --automation-write-root /work` | 33 | 11.5k | roots |
| wordcraft | `mcp --automation-read-root … --automation-write-root …` | 18 | 2.7k | roots |
| gridcraft | `mcp` | 22 | 5.6k | **none** — only the Docker mount bounds it |
| deckcraft | `mcp --automation-read-root … --automation-write-root …` | 25 | 4.3k | roots |
| designcraft | `mcp --automation-read-root … --automation-write-root …` | 26 | 5.7k | roots |

All six at once is ~26k tokens of tool definitions on every request — a trivial `ask` cost
25.4k tokens / $0.007 / 6.8 s before the model said a word. Two switches cut that:

- **Lazy servers.** `"lazy": true` on a server in `.mcp.json` (or `--mcp-lazy` for all of
  them) exposes it through two meta tools instead of its catalog: `<name>__tools` lists
  names with one-line descriptions, or one tool's full input schema when given `name`;
  `<name>__call` invokes a tool by name with an arguments object (repaired against the
  schema like a directly-registered tool). ~300 tokens per server per request instead of
  thousands. The same trivial `ask` with all six lazy: **3.1k tokens, $0.0004, 2.4 s**.
  The price is one discovery call per unfamiliar tool, so keep the server a task centres
  on eager (pdfcraft `--compact` here) and make the rest lazy — the shipped
  [`mcp.json`](examples/craft-tools/mcp.json) does exactly that. A skill recipe that
  carries the schemas removes even the discovery call.
- **Per-task selection.** `--mcp-servers pdfcraft,gridcraft` starts only those servers
  from the config; unknown names are reported on stderr, not ignored.

Measured on the wordcraft memo flow (heading + paragraph + bullets, saved and verified),
all six servers lazy, deepseek-v4-flash: first cut 36 steps / $0.007 — same money as the
eager run, more steps because wordcraft's API is one `execute` command per text operation,
the worker looked two schemas up separately and twice passed the meta tool's own name to
`__call`. Three bridge changes brought it to **22 steps with zero tool errors**, one
discovery call: the `__tools` listing now carries each tool's parameter signature
(`set_cell(sheet, cell, value, format?) — …`), `__call` resolves namespaced names
(`wordcraft__type_text`) and answers `name: "wordcraft__tools"` with the listing instead
of an error, and identical tool calls issued in one step run once and share the result
(deepseek had called `list_commands` twice in parallel — 154 KB into context twice).
gridcraft budget sheet under the same settings: 12 steps, one discovery call, no errors.

Two bridge limits this measurement exposed and fixed: a capped run (`--max-cost` without
`--steps`) silently got a 12-step budget instead of the documented 50, and MCP results
had no size cap — wordcraft's `list_commands` returns its whole 154 KB reference, which
then rode along in every later request (one 10-step docx run went from $0.006 to $0.054).
Results are now capped at 24 KB, head-biased, with a marker telling the worker to ask for
a specific item.

Verified through open-agent with all six wired, deepseek-v4-flash:
- wordcraft: new document → heading + paragraph → `save_document summary.docx` → reopen and
  `get_text` — 10 steps, $0.006 (one wrong command id, recovered via `list_commands`);
- gridcraft: new workbook → `write_range` → formulas via `set_cell` → `evaluate_formula` →
  `save_workbook revenue.xlsx` → reopen `read_range` — 8 steps, $0.002;
- the vectorcraft → pdfcraft chart report above: 18 steps, $0.011 once the skill carried the
  real `create_graph` shape (`series` = names, `rows` = one row per category) and
  `set_paint` for colour — a guessed shape had rendered a single black bar.

The combined flow is exercised by [`examples/craft-tools/skills/craft-report/SKILL.md`](examples/craft-tools/skills/craft-report/SKILL.md):
vectorcraft draws a column chart (`run_command file.new` → `draw_shape` → `create_graph` →
`add_text` → `export png`), then pdfcraft lays out the page (`doc_create` → `page_add_text` →
`page_add_image` of that PNG → `doc_header_footer` → `doc_save` → preview). Verified with
deepseek-v4-flash: 20 steps, $0.05 — two servers' tool definitions (~11k tokens) ride every
request, which is where the cost goes; keep the step budget at the default 50.

The office servers have their own recipe, [`examples/craft-tools/skills/office-docs/SKILL.md`](examples/craft-tools/skills/office-docs/SKILL.md)
(schemas pulled from `tools/list` and `list_commands`, not guessed): wordcraft builds the
whole document in one `batch` instead of one `execute` per operation, designcraft formats
text at the caret (`frame.create caret:true` → `type.char` → `text.insert` — text passed to
`frame.create` directly stays 12 pt black), deckcraft and gridcraft use their direct tools.
Verified with deepseek-v4-flash, each run starting only its server (`--mcp-servers`):
memo.docx 7 steps / $0.0023 (22 steps without the skill), 3-slide deck with a chart 17 steps
/ $0.0035, A4 poster + PNG 9 steps / $0.0024.

### 2026-12 refresh (release tags, strict arguments)

Rebuilt from the release tags and re-driven with `-f openai` (gpt-6-luna), `--max-cost 0.10`,
a temp git repo per scenario, the skills copied to `.agents/skills`:

| scenario | steps | cost | result |
|---|---|---|---|
| `/pdf-author` brief (title, subtitle, body, footer, PNG preview) | 12 | $0.0028 | ✅ PDF + preview correct, zero tool errors |
| `/office-docs` memo.docx (heading, paragraph, 3x3 table) + 2-slide deck.pptx with a positioned chart + slide2.png | 14 | $0.0043 | ✅ table and chart present, chart inside the slide |

What changed upstream that the skills now reflect: every server rejects argument names it does
not declare (the error lists the accepted ones); deckcraft `insert_chart` / `insert_table`
take `x`/`y`/`w`/`h` (without them the box lands at a default spot); wordcraft has an
`insert_table {values, header}` tool and a `doc` id on its tools; designcraft `render_page`
may write to `path`. The bridge side: for a tool whose input schema is closed
(`additionalProperties: false`) open-agent drops top-level argument names the schema does not
list before forwarding, and appends `note: ignored unknown argument(s) …` to the result (or
the error) so the model stops sending them. pdfcraft's `--compact` mode hides the inner tools
behind `tool_call {name, arguments}`, whose schema cannot be checked client-side — the
server's own -32602 answer does that job there.

### Editing documents that already exist

The realistic case is not authoring from scratch but "here is a file, change this". Verified
with deepseek-v4-flash, no skill, each server lazy and started alone, the worker told to edit
in place and keep everything else:

- `budget.xlsx` — add a VAT column and a gross column with formulas, extend the totals row:
  13 steps, $0.011, zero errors; every original cell and formula intact (`open_workbook` →
  `read_range formulas:true` → `write_range` → `save_workbook`).
- `memo.docx` — rename the heading, replace a phrase inside a paragraph, append a bullet to
  the existing list: 23 steps, $0.030; styles (Heading1, ListParagraph numbering) preserved.
  Cost went into seven `__tools` lookups — wordcraft's verbs ("bullet", "replace") are
  commands inside `execute`, not tools, so three filtered listings came back empty.
- `results.pptx` — change one chart value and its title, edit a bullet on another slide:
  21 steps, $0.020; slide count and the rest unchanged. Three "no such shape" errors from
  guessed shape ids before the worker re-ran `inspect_slide`.

All three files were byte-checked (unzipped XML) before and after. Bridge change from this
round: an empty `__tools filter` now answers with the full listing plus a hint about
sub-commands instead of an error, since the worker's next step was always that listing.

### One `do`, five documents, all six servers

The stress test: one goal, five deliverables from the same numbers — `sales.xlsx` (formulas,
bold header), `chart.png` (vectorcraft), `report.pdf` (pdfcraft, chart embedded), `summary.docx`,
`deck.pptx` (3 slides, chart) — all servers lazy, both skills available, `do` plans the DAG.
Final state after seven iterations: **5/5 correct, 60 steps, $0.079, 3 min 05 s, `ok: true`**,
every task routed to deepseek-v4-flash by the router's new `mcp` bucket.

The first six runs each exposed a defect in open-agent rather than in the servers, all fixed
and tested now:

- **Acceptance checks that cannot run** — the planner imported `python-docx`/`PyPDF2`; the
  verifier failed correct files for a missing module. A `ModuleNotFoundError`/"command not
  found" acceptance is now *Broken*, not failed: the task is judged by the critic gate instead.
- **Loop guards that never fired** — the stuck nudge appended a running count to the error
  text, so the identical-call guard never saw an identical result (codestral: 113 identical
  `doc_open` calls, $0.08). Both guards now fingerprint the raw result, and either one ends the
  task as a partial past its limit (6 identical calls; the same error 10 times with varying
  arguments) so the orchestrator can retry with another model.
- **`ok: true` with a failed branch** — a run whose side task failed reported success and shipped
  a 0-byte `report.pdf`. It is now a `PartialRunError`: `ok: false`, the terminal answer kept.
- **Wrong acceptance → wrong deliverable** — the planner treated a PDF as a zip and asserted a
  `<w:bullet>` tag Word never writes; told to "make it pass", workers saved a Word file as
  `report.pdf` and littered `wtest*.docx`. Prompt rules did not stick (minimax-m2.1 plans — model since removed), so
  document deliverables now get a *generated* structural acceptance (exists, size, format magic,
  main zip part; `LC_ALL=C grep -a` because BSD grep rejects PNG's 0x89 in a UTF-8 locale) and
  the worker is told to follow the goal, not a contradicting check.
- **Siblings clobbering deliverables** — a retry worker for `chart.png` overwrote the correct
  `report.pdf` a sibling had just produced. Every DAG task now carries a file-ownership boundary.
- **Apply guard vs MCP** — a worker that had just saved a `.docx` through the server was nudged
  to "write the change to disk" with `edit_file`; mutating MCP tools now count as applied.
- Replanned sub-tasks are traced as `t2/t1`, not as a second `t1`.

## 5. What this exercise fixed in open-agent

Wiring a spec-compliant server exposed real bugs that now have tests:

- the MCP transport wrote LSP `Content-Length` frames; MCP stdio is newline-delimited JSON
  (the reader now auto-detects both, the writer follows the connection's framing);
- `--mcp` tools were never registered for the `ask` role;
- stringified nested arguments (`"arguments": "{\"doc\":1}"`) are coerced to the object the
  tool's schema declares; empty optional values are dropped;
- a worker repeating the *same* error with *different* arguments now gets an explicit
  "re-read the error literally" nudge from the third time;
- lazy servers (`"lazy": true` / `--mcp-lazy`) and `--mcp-servers` for per-task selection;
  MCP results capped at 24 KB; the 12-step budget that capped runs still got is gone;
- a lazy server's `__tools` takes `filter` (substring over name/description — for catalogs
  the size of pdfcraft's 170) and appends the calls that worked in earlier runs: every
  successful `__call` with its required arguments present is remembered in the shared
  memory store as `mcp:<server>:<tool>`, so a repeat task drives a known tool with no
  discovery step at all;
- results of tools the server annotates `readOnlyHint` are cached per arguments until the
  next mutating call on that server; a repeated large lookup comes back as a short preview
  plus a pointer to the earlier result instead of re-entering the context in full;
- a provider that dies mid-generation is no longer taken for an answer. OpenRouter reports
  it as HTTP 200 with `finish_reason: "error"`, an `error` object on the choice and whatever
  partial message it had — observed as the tool call `{"arguments":,"name":"batch"` from an
  upstream with "no capacity available", which the worker then retried for 50 steps. The
  client now treats it as a retryable failure (stream and non-stream), rebuilds the request
  with that upstream in `provider.ignore` for ten minutes, and only surfaces the error when
  text had already streamed to the terminal. `OPEN_AGENT_DUMP_REQUESTS=<dir>` writes every
  request body and raw response there — it is how this one was found.
