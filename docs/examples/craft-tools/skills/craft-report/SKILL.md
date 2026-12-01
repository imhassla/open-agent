---
description: Build an illustrated PDF report — draw a chart or figure with the vectorcraft MCP tools, export it as PNG, then lay out the PDF with the pdfcraft MCP tools (schemas included, no discovery)
---
If the vectorcraft server is wired LAZY (the shipped mcp.json does this — you see only
`vectorcraft__tools` and `vectorcraft__call`), every `vectorcraft__<tool> {...}` line below
means `vectorcraft__call {"name": "<tool>", "arguments": {...}}`; the arguments are
complete here, do not call `vectorcraft__tools` first.

Two MCP servers are available: `vectorcraft__*` (vector drawing, ~25 direct tools) and
`pdfcraft__*` (PDF, compact mode: core tools direct, everything else through
`pdfcraft__tool_call {"name": "<tool>", "arguments": {...}}` — `arguments` must be a JSON
object, never a string). Do NOT call tool_search; the schemas you need are below. Do not use
bash or write_file — the MCP tools write every file. Coordinates are points, origin top-left.

## Part A — draw the figure with vectorcraft

1. New document (pixels): vectorcraft__run_command {"command": "file.new", "params": {"width": 800, "height": 500}}
2. Shapes: vectorcraft__draw_shape {"shape": "rectangle", "x": 0, "y": 0, "width": 800, "height": 500, "fill": "#F4F6FA"}
   (`ellipse`: x,y,width,height · `polygon`: cx,cy,radius,sides · `star`: cx,cy,radius1,radius2,points · `line`: x1,y1,x2,y2;
   `fill`/`stroke` are "#RRGGBB", `strokeWidth` a number)
3. A chart in one call — note the data shape: `series` is the list of series NAMES, `categories`
   the category labels, and `rows` one row of numbers PER CATEGORY (one value per series):
   vectorcraft__create_graph {"type": "column", "x": 60, "y": 60, "width": 680, "height": 360,
   "series": ["Revenue"], "categories": ["Q1", "Q2", "Q3"], "rows": [[3.1], [3.6], [4.2]]}
   (types: column, stackedColumn, bar, stackedBar, line, area, scatter, pie, radar; or pass
   "csv": ",Revenue\nQ1,3.1\nQ2,3.6\nQ3,4.2" instead of series/categories/rows)
   The new graph is selected and black by default — colour it right away:
   vectorcraft__set_paint {"fill": "#1F3A93"}
4. Labels: vectorcraft__add_text {"text": "Revenue, $M", "x": 60, "y": 30, "size": 18, "color": "#1F3A93", "justify": "left"}
5. Export the PNG the PDF will embed: vectorcraft__export {"path": "chart.png", "format": "png", "scale": 2}
   (the file lands in the working directory; `vectorcraft__render_preview {}` shows you the artboard inline)

## Part B — lay out the PDF with pdfcraft

6. pdfcraft__tool_call name "doc_create", arguments {"from": "blank", "pages": 1, "width": 595, "height": 842, "name": "report"}
   → returns {"doc": <id>}.
7. Title: pdfcraft__tool_call name "page_add_text", arguments {"doc": <id>, "page": 1, "text": "...", "at": [72, 80],
   "size": 24, "font": "Helvetica", "bold": true, "color": "#1F3A93", "align": "center", "width": 451}
8. Embed the figure: pdfcraft__tool_call name "page_add_image", arguments {"doc": <id>, "page": 1, "path": "chart.png",
   "rect": [72, 140, 451, 282]}   (rect = x, y, width, height; keep the PNG's aspect ratio — 800x500 → 451x282)
9. Body text below the image: page_add_text at [72, 450], size 11, color "#000000", align "left", width 451.
10. Footer: pdfcraft__tool_call name "doc_header_footer", arguments {"doc": <id>, "footer_center": "...", "font_size": 8, "color": "#808080"}
11. Save (direct): pdfcraft__doc_save {"doc": <id>, "path": "report.pdf", "full": true}
12. ALWAYS export the preview (via tool_call — it is not a compact-mode direct tool):
    pdfcraft__tool_call name "doc_export_images", arguments {"doc": <id>, "folder": "preview", "format": "png", "dpi": 72}
13. Verify with pdfcraft__text_extract {"doc": <id>} that the text blocks are present, then call final_answer.

Both servers reject any argument name that is not in the tool's schema (-32602). If a call rejects a key, the error names the accepted keys — fix only that key; do not retry
with different values. Budget: Part A ≈ 5 calls, Part B ≈ 7 calls.
