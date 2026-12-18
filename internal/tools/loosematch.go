package tools

import (
	"fmt"
	"strconv"
	"strings"
)

// Recovery for an edit whose search text has no exact occurrence. Cheap workers
// miss for a handful of mechanical reasons — read_file's "    12\t" line-number
// gutter copied into old_string, trailing whitespace, tabs re-typed as spaces —
// and each miss used to cost a blind retry (often several, ending in the
// stuck-guard abort). Two tiers:
//
//   - safe normalizations are APPLIED: a stripped line-number gutter, and a
//     line-for-line match that differs only in trailing whitespace. The model's
//     intent is unambiguous and the replacement text needs no rewriting.
//   - an indentation-only match is NOT applied (re-indenting the replacement is
//     a guess that can break Python/YAML); instead the error quotes the file's
//     exact lines so the next attempt can copy them verbatim.

// Only strip read_file's exact %6d gutter. Numeric TSV fields can
// look identical, so require sequential numbers, check the actual
// position after matching, and strip only copied prefixes in repl.
func stripGutter(old, repl string) (string, string, int) {
	lines := strings.Split(old, "\n")
	prefixes := make(map[string]bool)
	first := 0
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		prefix, body, ok := strings.Cut(line, "\t")
		if !ok || len(prefix) < 6 {
			return old, repl, 0
		}
		n, err := strconv.Atoi(strings.TrimSpace(prefix))
		if err != nil || n <= i || fmt.Sprintf("%6d", n) != prefix {
			return old, repl, 0
		}
		if first == 0 {
			first = n - i
		}
		if n-i != first {
			return old, repl, 0
		}
		prefixes[prefix] = true
		lines[i] = body
	}
	if first == 0 {
		return old, repl, 0
	}
	replacement := strings.Split(repl, "\n")
	for i, line := range replacement {
		if prefix, body, ok := strings.Cut(line, "\t"); ok && prefixes[prefix] {
			replacement[i] = body
		}
	}
	return strings.Join(lines, "\n"), strings.Join(replacement, "\n"), first
}

// lineMatch finds whole-line windows of content equal to old's lines under
// norm. It returns the byte span [start,end) of each window (the last line's
// line ending excluded).
func lineMatch(content string, oldLines []string, norm func(string) string) [][2]int {
	file := strings.SplitAfter(content, "\n")
	// SplitAfter appends an empty suffix after the final newline. Counting
	// that suffix as a blank line lets stale multi-line edits match at EOF.
	if file[len(file)-1] == "" {
		file = file[:len(file)-1]
	}
	offs := make([]int, len(file)+1)
	for i, l := range file {
		offs[i+1] = offs[i] + len(l)
	}
	want := make([]string, len(oldLines))
	for i, l := range oldLines {
		want[i] = norm(l)
	}
	var hits [][2]int
	for i := 0; i+len(want) <= len(file); i++ {
		ok := true
		for j, w := range want {
			if norm(strings.TrimSuffix(file[i+j], "\n")) != w {
				ok = false
				break
			}
		}
		if ok {
			end := offs[i+len(want)]
			if last := file[i+len(want)-1]; strings.HasSuffix(last, "\r\n") {
				end -= 2
			} else if strings.HasSuffix(last, "\n") {
				end--
			}
			hits = append(hits, [2]int{offs[i], end})
		}
	}
	return hits
}

func trimRightWS(s string) string { return strings.TrimRight(s, " \t\r") }

// looseReplace retries a search that has no exact occurrence in content. When
// one safe normalization yields exactly one WHOLE-LINE occurrence it returns
// the edited content and a short note on what was tolerated. Otherwise it
// returns ok=false and a hint for the error message ("" when it has none).
//
// Matching is always line-aligned: a normalized search that only occurs inside
// a longer line ("x := 1" in "max := 1") is not a match.
func looseReplace(content, old, repl string) (out, note string, ok bool, hint string) {
	var notes []string
	// Stripping the gutter on a final numbered blank line exposes the
	// preceding newline. That separator is part of the body, not an ending.
	oldEnding := strings.HasSuffix(old, "\n")
	replEnding := strings.HasSuffix(repl, "\n")
	old, repl, first := stripGutter(old, repl)
	if first > 0 {
		notes = append(notes, "ignored the line-number prefixes copied from read_file")
	}
	// A search ending in a newline covers whole lines including the last
	// one's ending; a replacement without one deletes that ending too.
	eatEnding := oldEnding && !replEnding
	oldBody, replBody := old, repl
	if oldEnding {
		oldBody = strings.TrimSuffix(old, "\n")
	}
	if oldEnding && replEnding {
		// lineMatch leaves the file's ending in place. Drop the entire
		// replacement ending so a CRLF does not become CR CR LF.
		replBody = strings.TrimSuffix(repl[:len(repl)-1], "\r")
	}
	if strings.TrimSpace(oldBody) == "" {
		return "", "", false, ""
	}
	oldLines := strings.Split(oldBody, "\n")
	switch hits := lineMatch(content, oldLines, trimRightWS); len(hits) {
	case 1:
		start, end := hits[0][0], hits[0][1]
		if first > 0 && strings.Count(content[:start], "\n")+1 != first {
			return "", "", false, "line numbers do not match the file; read the range again and copy the exact text"
		}
		crlf := strings.HasPrefix(content[end:], "\r\n") || strings.Contains(content[start:end], "\r\n")
		// A single unterminated last line has no ending of its own.
		// Extend it using the separator immediately before it.
		if end == len(content) && len(oldLines) == 1 {
			crlf = strings.HasSuffix(content[:start], "\r\n")
		}
		// A numbered CRLF replacement from read_file can retain the
		// final CR even when the search text has been normalized.
		// Its line ending is already present in the untouched suffix.
		if first > 0 && !oldEnding && strings.HasPrefix(content[end:], "\r\n") {
			replBody = strings.TrimSuffix(replBody, "\r")
		}
		matched := content[start:end]
		if eatEnding {
			if strings.HasPrefix(content[end:], "\r\n") {
				end += 2
			} else if strings.HasPrefix(content[end:], "\n") {
				end++
			}
		}
		if crlf && len(oldLines) > 1 && strings.Count(replBody, "\n") == len(oldLines)-1 {
			replBody = preserveLineSeparators(matched, replBody)
		} else if crlf {
			// A replacement can mix copied CRLF lines and newly typed LF lines.
			replBody = strings.ReplaceAll(replBody, "\r\n", "\n")
			replBody = strings.ReplaceAll(replBody, "\n", "\r\n")
		}
		if len(notes) == 0 {
			notes = append(notes, "matched ignoring trailing whitespace")
		}
		return content[:start] + replBody + content[end:], strings.Join(notes, "; "), true, ""
	case 0:
	default:
		return "", "", false, fmt.Sprintf("ignoring whitespace it matches %d places — add surrounding lines to make it unique", len(hits))
	}
	hits := lineMatch(content, oldLines, strings.TrimSpace)
	if len(hits) == 1 {
		h := hits[0]
		line := strings.Count(content[:h[0]], "\n") + 1
		exact := content[h[0]:h[1]]
		if len(exact) > 2000 {
			exact = clipBytes(exact, 2000) + "\n…"
		}
		return "", "", false, fmt.Sprintf("the same lines exist at line %d with DIFFERENT indentation — copy them exactly as they are in the file:\n%s", line, exact)
	}
	if len(hits) > 1 {
		return "", "", false, fmt.Sprintf("ignoring indentation it matches %d places — add surrounding lines to make it unique", len(hits))
	}
	if first > 0 {
		return "", "", false, numberedMismatch(content, first, oldLines)
	}
	return "", "", false, closestLineHint(content, oldLines)
}

// A same-height replacement has a corresponding source separator at
// every boundary. Preserve each one even when the file mixes LF and CRLF.
func preserveLineSeparators(src, repl string) string {
	var b strings.Builder
	b.Grow(len(repl))
	for {
		line, tail, ok := strings.Cut(repl, "\n")
		if !ok {
			b.WriteString(line)
			return b.String()
		}
		original, rest, _ := strings.Cut(src, "\n")
		b.WriteString(strings.TrimSuffix(line, "\r"))
		if strings.HasSuffix(original, "\r") {
			b.WriteByte('\r')
		}
		b.WriteByte('\n')
		src, repl = rest, tail
	}
}

// Report the first stale line in the requested range. A trailing blank
// can be valid even when the lines above it have changed.
func numberedMismatch(content string, first int, want []string) string {
	for n := 1; n < first && content != ""; n++ {
		_, content, _ = strings.Cut(content, "\n")
	}
	for i, expected := range want {
		line, rest, _ := strings.Cut(content, "\n")
		if content == "" || trimRightWS(line) != trimRightWS(expected) {
			found := "EOF"
			if content != "" {
				found = strconv.Quote(clipBytes(strings.TrimSuffix(line, "\r"), 200))
			}
			if trimRightWS(expected) == "" {
				return fmt.Sprintf("expected a blank line at line %d, found %s", first+i, found)
			}
			return fmt.Sprintf("expected %q at line %d, found %s", clipBytes(expected, 200), first+i, found)
		}
		content = rest
	}
	return ""
}

// closestLineHint points at the file line most similar to the search's first
// non-blank line (word overlap), so a stale or misremembered search gets a
// concrete anchor instead of a bare "not found".
func closestLineHint(content string, oldLines []string) string {
	first := ""
	for _, l := range oldLines {
		if strings.TrimSpace(l) != "" {
			first = strings.TrimSpace(l)
			break
		}
	}
	want := strings.Fields(first)
	if len(want) == 0 {
		return ""
	}
	// Count each word at most as often as it occurs in the search.
	// Reset counts lazily by line number, without allocating per line.
	type frequency struct{ limit, line, seen int }
	freq := make([]frequency, len(want))
	words := make(map[string]*frequency, len(want))
	for i, w := range want {
		if words[w] == nil {
			words[w] = &freq[i]
		}
		words[w].limit++
	}
	best, bestLine, bestText := 0.0, 0, ""
	line := 0
	for l := range strings.SplitSeq(content, "\n") {
		line++
		common, count := 0, 0
		for w := range strings.FieldsSeq(l) {
			count++
			f := words[w]
			if f == nil {
				continue
			}
			if f.line != line {
				f.line, f.seen = line, 0
			}
			if f.seen < f.limit {
				common++
				f.seen++
			}
		}
		score := float64(common) / float64(max(count, len(want)))
		if score > best {
			best, bestLine, bestText = score, line, strings.TrimSpace(l)
		}
	}
	if best < 0.5 {
		return ""
	}
	if len(bestText) > 200 {
		bestText = clipBytes(bestText, 200) + "…"
	}
	return fmt.Sprintf("closest line is %d: %s", bestLine, bestText)
}

// missError formats a not-found edit error. The "not found in" wording is what
// the fault profile (telemetry/faults.go) classifies edit misses by.
func missError(prefix, path, hint string) error {
	// A known cause comes FIRST: cheap models act on the first clause, and the
	// generic "re-read it" sent them to re-read a file that had not changed.
	if hint != "" {
		return fmt.Errorf("%s not found in %s — %s; otherwise read_file the exact range again and copy the text exactly, including indentation", prefix, path, hint)
	}
	return fmt.Errorf("%s not found in %s — the file may have changed since you read it: read_file the exact range again (grep -n to find it) and copy the text exactly, including indentation", prefix, path)
}
