---
description: Create a styled PDF from scratch with the pdfcraft MCP tools (schemas included — no tool discovery needed)
---
Recipe for authoring a PDF with the `pdfcraft__*` MCP tools. Do NOT call tool_search — every
schema you need is here. Pages use points, origin at the top-left. A4 = 595 x 842 points.

In `--compact` mode only the core tools are direct calls (doc_open, doc_info, doc_save,
doc_close, page_render, text_extract, text_find, doc_combine, doc_split, edit_undo,
doc_export_images …). Every OTHER tool is invoked through the meta tool:
  pdfcraft__tool_call {"name": "<tool>", "arguments": { ...that tool's arguments... }}
`arguments` must be a JSON object, never a string.

1. Create the document (via tool_call):
   name "doc_create", arguments {"from": "blank", "pages": 1, "width": 595, "height": 842, "name": "brief"}
   → returns {"doc": <id>, ...}. Use that doc id below.

2. Add styled text, one call per block (via tool_call, name "page_add_text"):
   arguments {"doc": <id>, "page": 1, "text": "...", "at": [x, y], "size": <pt>,
              "font": "Helvetica", "bold": true|false, "italic": false,
              "color": "#RRGGBB", "align": "left"|"center"|"right", "width": <pt>}
   - `at` is the top-left of the text box; `width` is the wrap width. A centered title:
     at [72, 90], width 451, align "center". Body text: at [72, y], width 451, align "left".
   - Add blocks top to bottom and keep a RUNNING y — never guess positions: with width 451
     a block of C characters at size S wraps to about L = ceil(C / (900 / S)) lines and is
     L x S x 1.25 points tall (10 pt body: ~90 chars per line, 12.5 pt per line). Worked
     example: heading (size 13, bold) at y=140 → its body (10 pt, 520 chars = 6 lines = 75 pt)
     at y=160 → next heading at 160 + 75 + 22 = 257. Gaps larger than ~25 pt between a
     body and the next heading look broken. A page holds body text from y=72 down to y=770; when the
     next block would cross 770, continue on the next page (doc_create with "pages": 2
     up front, or add later) at y=72. Leaving a third of a page blank is a layout bug.
   - A list of sources: ONE block with one entry per line, joined with "\n" (not spaces),
     size 8, so each URL starts its own line: "1. https://...\n2. https://...".

3. Footer/header on every page — call it ONCE, after all pages exist (via tool_call, name "doc_header_footer"):
   arguments {"doc": <id>, "footer_center": "Brief title — <<Page 1 of n>>", "font_size": 8, "color": "#808080"}
   Page-number tokens are exactly `<<1>>` (page number), `<<n>>` (page count), `<<1 of n>>`,
   `<<Page 1 of n>>` — nothing else is substituted ("(page)", "{page}", "%p" print literally).
   To change an existing footer pass "replace": true instead of adding a second one.

4. Images (optional, via tool_call, name "page_add_image"):
   arguments {"doc": <id>, "page": 1, "path": "logo.png", "rect": [x, y, w, h]}

5. Save (direct): pdfcraft__doc_save {"doc": <id>, "path": "brief.pdf", "full": true}

6. ALWAYS export a preview when the task asks for one — it is a deliverable, not optional,
   and text_extract does not replace it. It is NOT a compact-mode direct tool, call it via:
   pdfcraft__tool_call name "doc_export_images", arguments {"doc": <id>, "folder": "preview", "format": "png", "dpi": 72}
   pdfcraft rejects any argument name that is not in the tool's schema (-32602, "unknown argument").
   If a call rejects a key, the error lists the accepted keys — fix only that key, do not
   retry with different values.

7. Verify with pdfcraft__text_extract {"doc": <id>} that every block is present, then call
   final_answer. Do not use bash or write_file; the MCP tools write the files.

For multi-page documents: create with "pages": N, or append a page when the running y
runs out: pdfcraft__tool_call name "page_insert_blank", arguments {"doc": <id>, "at": <current page count + 1>, "width": 595, "height": 842}
(`at` is the 1-based position of the new page). Address each block with its "page".
Budget roughly 3-4 tool calls per page.
