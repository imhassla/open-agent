---
description: Author Word (.docx), Excel (.xlsx), PowerPoint (.pptx) and page-layout (.designcraft/PNG) documents through the wordcraft, gridcraft, deckcraft and designcraft MCP servers — exact calls included, no discovery, batched where the server supports it
---
The office servers are wired LAZY: each shows two tools, `<srv>__tools` and `<srv>__call`.
Every call below is `<srv>__call {"name": "<tool>", "arguments": {...}}` — `arguments` is a
JSON object, never a string. The arguments here are complete and verified: do NOT call
`<srv>__tools` or `list_commands` first, do not use bash/write_file for the files — the
servers write them. Paths are relative to the working directory. Do the part the task
asks for, then verify (one read-back call), then `final_answer`.

## Word document — wordcraft (one `batch`, not one call per operation)

wordcraft is a caret-driven editor; `batch` runs many commands in one call. Build the
whole document in ONE or TWO batches:

1. wordcraft__call {"name": "new_document", "arguments": {"template": "blank"}}
2. wordcraft__call {"name": "batch", "arguments": {"commands": [
     {"command": "para.heading1"}, {"command": "text.insert", "params": {"text": "Q3 Memo"}},
     {"command": "text.newParagraph"}, {"command": "para.style", "params": {"style": "Normal"}},
     {"command": "text.insert", "params": {"text": "First paragraph. Second sentence."}},
     {"command": "text.newParagraph"},
     {"command": "para.bullets"}, {"command": "text.insert", "params": {"text": "First bullet"}},
     {"command": "text.newParagraph"}, {"command": "text.insert", "params": {"text": "Second bullet"}},
     {"command": "text.newParagraph"}, {"command": "text.insert", "params": {"text": "Third bullet"}},
     {"command": "text.newParagraph"}, {"command": "para.bullets", "params": {"off": true}}
   ]}}
   Other commands in the same shape: `para.heading2`, `para.alignCenter`, `format.bold`
   {"value": true}, `format.size` {"size": 14}, `insert.table` {"rows": 3, "cols": 3},
   `insert.footer` {"text": "..."}, `insert.pageNumber` {"position": "bottom", "align": "center"},
   `insert.picture` {"path": "chart.png", "width": 400}. Keep the list style on until the last
   bullet's paragraph, then turn it off with {"off": true}.
   A table with its data is simpler as its own tool call, at the caret (between batches):
   wordcraft__call {"name": "insert_table", "arguments": {"values": [["Item","Qty"],["Pen",10],["Bag",1]], "header": true}}
   (`values` = rows of cells, all rows the same length; `header` repeats the first row on each page.)
   Every wordcraft tool takes an optional `doc` id (the `id` that new_document returns); leave it
   out while only one document is open.
3. Save (format follows the extension): wordcraft__call {"name": "save_document", "arguments": {"path": "memo.docx"}}
   (`.pdf`, `.md`, `.html` work the same way.)
4. Verify: wordcraft__call {"name": "get_text", "arguments": {}} — the body text — or
   `inspect_document` {} for styles/lists. `render_page` {"page": 1} shows the page.

## Spreadsheet — gridcraft

1. gridcraft__call {"name": "new_workbook", "arguments": {}}
2. Data in one call (rows of cells, numbers as numbers):
   gridcraft__call {"name": "write_range", "arguments": {"range": "A1", "values": [["Item","Qty","Price","Total"],["Pen",10,1.5,null],["Bag",1,20,null]]}}
3. Formulas one per cell: gridcraft__call {"name": "set_cell", "arguments": {"cell": "D2", "input": "=B2*C2"}}
   … and a total: {"cell": "D4", "input": "=SUM(D2:D3)"}
4. Looks: gridcraft__call {"name": "format_range", "arguments": {"range": "A1:D1", "bold": true, "fillColor": "#DCE6F1", "borders": "bottom"}}
   number formats: {"range": "C2:D4", "numberFormat": "#,##0.00"}
5. Chart from a range with headers: gridcraft__call {"name": "insert_chart", "arguments": {"range": "A1:B3", "type": "column", "title": "Qty by item", "at": "F2"}}
6. Save: gridcraft__call {"name": "save_workbook", "arguments": {"path": "budget.xlsx"}}  (.csv saves the active sheet)
7. Verify: gridcraft__call {"name": "read_range", "arguments": {"range": "A1:D4", "formulas": true}}

## Presentation — deckcraft

1. deckcraft__call {"name": "new_presentation", "arguments": {"theme": "Harbor"}}  (themes: DeckCraft, Harbor, Ember, Meadow, Nocturne, Paper; the deck starts with one title slide)
2. Put text on the title slide: deckcraft__call {"name": "inspect_slide", "arguments": {}} shows placeholder shape ids; then
   deckcraft__call {"name": "set_text", "arguments": {"id": "<title shape id>", "text": "Quarterly Results"}}
   — or skip the placeholders entirely and add your own boxes (below).
3. Content slides: deckcraft__call {"name": "add_slide", "arguments": {"layout": "titleAndContent", "title": "Highlights", "body": "Revenue +12%\nMargin +3 pts\nTwo launches"}}
   (each body line is a bullet; layouts: title, titleAndContent, sectionHeader, twoContent, comparison, titleOnly, blank)
4. Free text box on the current slide: deckcraft__call {"name": "add_text_box", "arguments": {"x": 60, "y": 400, "w": 600, "text": "Source: finance", "size": 12, "color": "#808080"}}
5. Chart slide: add_slide {"layout": "titleOnly", "title": "Revenue"} then
   deckcraft__call {"name": "insert_chart", "arguments": {"type": "column", "title": "Revenue, $M", "categories": ["Q1","Q2","Q3","Q4"], "series": [{"name": "Revenue", "values": [12, 15, 18, 22]}], "x": 60, "y": 140, "w": 560, "h": 320}}
   (`x`,`y`,`w`,`h` place the chart box — always give them. A table the same way: insert_table
   {"rows": 3, "cols": 2, "data": [["Item","Qty"],["Pen","10"],["Bag","1"]], "x": 60, "y": 140, "w": 560, "h": 150};
   `data` cells are strings.)
6. Picture: deckcraft__call {"name": "insert_picture", "arguments": {"path": "chart.png", "x": 80, "y": 120, "w": 560}}
7. Save: deckcraft__call {"name": "save_presentation", "arguments": {"path": "deck.pptx"}}
   PDF or images: deckcraft__call {"name": "export", "arguments": {"path": "deck.pdf"}} / {"path": "slide.png", "slide": 1}
8. Verify: deckcraft__call {"name": "inspect_document", "arguments": {}} — slide count and titles;
   `render_slide` {"slide": 1} to look at one.

## Page layout — designcraft

1. designcraft__call {"name": "new_document", "arguments": {"preset": "A4", "margins": 36, "title": "Poster"}}
   (sizes in points; 72 pt = 1 in; A4 = 595 x 842)
2. Several commands in one call: designcraft__call {"name": "batch", "arguments": {"commands": [
     {"command": "frame.create", "params": {"rect": [0, 0, 595, 160], "shape": "rectangle", "content": "graphic"}},
     {"command": "object.color", "params": {"color": "#1F3A93", "target": "fill"}},
     {"command": "frame.create", "params": {"rect": [36, 40, 559, 130], "content": "text", "caret": true}},
     {"command": "type.char", "params": {"attrs": {"size": 36, "fontStyle": "Bold", "fill": "[Paper]"}}},
     {"command": "text.insert", "params": {"text": "Big Title"}},
     {"command": "frame.create", "params": {"rect": [36, 200, 559, 700], "content": "text", "caret": true}},
     {"command": "type.char", "params": {"attrs": {"size": 12}}},
     {"command": "text.insert", "params": {"text": "Body paragraph one.\nBody paragraph two."}}
   ]}}
   `rect` is [x0, y0, x1, y1] in spread points. Text formatting applies at the CARET: create the
   text frame with `caret: true`, set `type.char` / `type.para` attrs, THEN `text.insert` — text
   passed to frame.create directly keeps the default 12 pt black. `[Paper]` is the white swatch.
   A graphic frame stays selected after frame.create, so `object.color` right after it fills it.
3. Image: designcraft__call {"name": "place_image", "arguments": {"path": "chart.png", "x": 36, "y": 400, "width": 523}}
4. Save + raster: designcraft__call {"name": "save_document", "arguments": {"path": "layout.designcraft"}}
   designcraft__call {"name": "export_png", "arguments": {"path": "layout.png", "page": 0, "scale": 1}}
5. Verify: designcraft__call {"name": "inspect_document", "arguments": {}} (pages, items) or
   `get_story` {} for the text; `render_page` {"page": 0} returns the page image.

The servers reject any argument name that is not in the tool's schema (-32602). If a call rejects a key, the error names the accepted keys — fix only that key and go on;
do not retry with different values. Budget: a document ≈ 4–6 calls, a 3-slide deck ≈ 6.
