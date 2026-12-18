package tools

import (
	"bytes"
	"fmt"
	"go/token"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/scanner"
	"unicode/utf8"
)

// Read just the first two tokens. Go comments can contain example
// package clauses and license headers may be arbitrarily long.
func goPackageClause(src io.Reader) string {
	var scan scanner.Scanner
	scan.Init(src)
	scan.Error = func(*scanner.Scanner, string) {}
	if scan.Scan() != scanner.Ident || scan.TokenText() != "package" || scan.Scan() != scanner.Ident || scan.ErrorCount != 0 {
		return ""
	}
	name := scan.TokenText()
	if !token.IsIdentifier(name) || name == "_" {
		return ""
	}
	return name
}

func filePackage(path string, entry fs.DirEntry) string {
	f, _, err := openRegularFile(path, entry)
	if err != nil {
		return ""
	}
	defer f.Close()
	return goPackageClause(f)
}

// Directory names are literal, even when they contain glob characters.
func hasSourceFile(dir, suffix string) bool {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), suffix) {
			return true
		}
	}
	return false
}

// checkShadowPackage blocks a systematic cheap-model failure: told to add code
// to "package foo", the worker creates a NEW subdirectory foo/ with the same
// package clause — it compiles as its own subpackage, the real package stays
// unchanged, and every consumer of the intended symbol breaks. Detect: a .go
// file landing in a directory that has no Go files yet, while an ANCESTOR
// directory already holds that exact package. Legitimate new subpackages use a
// name that doesn't shadow an ancestor, so they pass untouched.
func checkShadowPackage(path, content string) error {
	if strings.HasSuffix(path, ".py") {
		return checkPyShadow(path)
	}
	if !strings.HasSuffix(path, ".go") {
		return nil
	}
	pkg := goPackageClause(strings.NewReader(content))
	if pkg == "" || pkg == "main" {
		return nil
	}
	dir := filepath.Dir(path)
	if hasSourceFile(dir, ".go") {
		return nil // joining an established directory is always fine
	}
	// Walk up a few ancestors looking for the same package name.
	up := dir
	for i := 0; i < 6; i++ {
		parent := filepath.Dir(up)
		if parent == up {
			break
		}
		up = parent
		entries, _ := os.ReadDir(up)
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
				continue
			}
			if filePackage(filepath.Join(up, entry.Name()), entry) == pkg {
				// The redirect names the EXACT corrected path for the new file.
				// Never cite an existing file as an example: a worker read
				// "e.g. base.go" as the target and OVERWROTE it (field defect —
				// base.go and its Identity function were destroyed).
				suggested := filepath.Join(up, filepath.Base(path))
				return fmt.Errorf("package %q already lives in %s — write your NEW file as %s instead (do NOT overwrite any existing file, and do not create the directory %s: a same-named subpackage would compile separately and leave the real package unchanged)",
					pkg, up, suggested, dir)
			}
		}
	}
	return nil
}

// checkPyShadow blocks the Python translations of the shadow trap, all of them
// SAME-DIRECTORY collisions (where Python import resolution actually becomes
// ambiguous): writing X.py beside an existing package dir X/, writing into a
// fresh dir X/ beside an existing module X.py, and nesting pkg/pkg/.
func checkPyShadow(path string) error {
	dir := filepath.Dir(path)
	base := strings.TrimSuffix(filepath.Base(path), ".py")
	// X.py beside package dir X/ (dir already holds Python code).
	if hasSourceFile(filepath.Join(dir, base), ".py") {
		return fmt.Errorf("package directory %s already exists — add your code inside it (e.g. %s), not as a sibling module %s that shadows the package on import",
			filepath.Join(dir, base), filepath.Join(dir, base, "<file>.py"), filepath.Base(path))
	}
	// The remaining cases only apply to a FRESH directory (no .py files yet).
	if hasSourceFile(dir, ".py") {
		return nil
	}
	name := filepath.Base(dir)
	parent := filepath.Dir(dir)
	// Fresh dir X/ beside module X.py.
	if _, err := os.Stat(filepath.Join(parent, name+".py")); err == nil {
		return fmt.Errorf("module %s.py already exists in %s — add your code to that module (or restructure it explicitly); a new %s/ directory would shadow it on import",
			name, parent, name)
	}
	// Nested pkg/pkg/: parent dir has the same basename and already holds code.
	if filepath.Base(parent) == name {
		if hasSourceFile(parent, ".py") {
			return fmt.Errorf("directory %s is already package %q — write your file THERE, not in a nested same-named %s/ subpackage",
				parent, name, name)
		}
	}
	return nil
}

// FindShadowPackages reports shadow-package collisions under root, after the
// fact — the write_file guard blocks the tool path, but workers also create
// these via bash heredocs; the verifier calls this to catch every route.
// Go: a directory whose package clause duplicates an ANCESTOR's package.
// Python (same-directory collisions, where imports actually go ambiguous):
// module X.py beside package dir X/, and nested same-named pkg/pkg/.
// Returned entries look like "bench (package bench shadows .)".
func FindShadowPackages(root string) []string {
	root = filepath.Clean(root)
	pkgOf := map[string]string{}
	pyDirs := map[string][]string{}
	var dirs []string
	// Collect both languages in the same walk. Re-globbing every directory
	// would rescan its entries and interpret literal path characters.
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && (noiseDir(d.Name()) || d.Name() == "__pycache__") {
				return filepath.SkipDir
			}
			return nil
		}
		if p == root {
			return nil
		}
		dir := filepath.Dir(p)
		switch filepath.Ext(d.Name()) {
		case ".py":
			pyDirs[dir] = append(pyDirs[dir], p)
		case ".go":
			if pkgOf[dir] == "" {
				if pkg := filePackage(p, d); pkg != "" && pkg != "main" {
					pkgOf[dir] = pkg
					dirs = append(dirs, dir)
				}
			}
		}
		return nil
	})
	var pyOut []string
	for dir, mods := range pyDirs {
		// X.py beside package dir X/.
		for _, m := range mods {
			base := strings.TrimSuffix(filepath.Base(m), ".py")
			if len(pyDirs[filepath.Join(dir, base)]) > 0 {
				rel, _ := filepath.Rel(root, m)
				pyOut = append(pyOut, fmt.Sprintf("%s (module shadows sibling package %s/)", rel, base))
			}
		}
		// Nested same-named pkg/pkg/.
		parent := filepath.Dir(dir)
		if dir != root && filepath.Base(parent) == filepath.Base(dir) && len(pyDirs[parent]) > 0 {
			rel, _ := filepath.Rel(root, dir)
			pyOut = append(pyOut, fmt.Sprintf("%s (nested same-named Python package)", rel))
		}
	}
	sort.Strings(pyOut)
	var out []string
	for _, dir := range dirs {
		if dir == root {
			continue
		}
		for up := filepath.Dir(dir); ; up = filepath.Dir(up) {
			if anc, ok := pkgOf[up]; ok && anc == pkgOf[dir] && up != dir {
				rel, _ := filepath.Rel(root, dir)
				relUp, _ := filepath.Rel(root, up)
				out = append(out, fmt.Sprintf("%s (package %s shadows %s)", rel, pkgOf[dir], relUp))
				break
			}
			if up == root {
				break
			}
		}
	}
	return append(out, pyOut...)
}

// resolveNear recovers from a mis-pathed file reference — models routinely glue a
// Go import path or module prefix onto a filename ("oalab/pipeline/pipeline.go"
// for "./pipeline.go"), and each ENOENT otherwise costs a full model round-trip.
// It tries progressively stripping leading path components, then a bounded
// basename search under cwd. Returns the matches found (empty = unresolvable).
func resolveNear(path string) []string {
	// 1) Strip leading components: a/b/c.go → b/c.go → c.go.
	parts := strings.Split(filepath.ToSlash(path), "/")
	for i := 1; i < len(parts); i++ {
		cand := filepath.Join(parts[i:]...)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return []string{cand}
		}
	}
	// 2) Bounded walk matching the basename (skip VCS/dependency dirs).
	base := filepath.Base(path)
	var matches []string
	seen := 0
	_ = filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			n := d.Name()
			if n == ".git" || n == "node_modules" || n == "vendor" || n == "__pycache__" || (len(n) > 1 && strings.HasPrefix(n, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if seen++; seen > 20000 || len(matches) > 5 {
			return filepath.SkipAll
		}
		if d.Name() == base {
			matches = append(matches, p)
		}
		return nil
	})
	return matches
}

// notFoundHint formats an ENOENT with recovery guidance from resolveNear matches.
func notFoundHint(path string, matches []string) string {
	if len(matches) == 0 {
		return ""
	}
	return fmt.Sprintf("%s does not exist; similar files: %s", path, strings.Join(matches, ", "))
}

// readFileDefaultChars caps a whole-file read; rangeMaxChars caps a line-range
// read (a range read is an explicit "show me more" so it gets a higher budget).
// Both matter twice over: the payload is re-sent with the conversation on every
// subsequent agent step, so an unbounded read multiplies its token cost by the
// steps remaining.
const (
	// 12k, not 30k: traces showed two ~24k whole-file reads making up ~74% of a
	// one-function fix (re-sent every later step). A truncated read carries an
	// outline of the rest, so the model can range-read exactly what it needs.
	readFileDefaultChars = 12000
	rangeMaxChars        = 60000
)

// openRegularFile rejects devices and pipes before opening them. A directory
// walker can supply its entry to avoid another path lookup for regular files.
func openRegularFile(path string, entry fs.DirEntry) (*os.File, int64, error) {
	return openRegularFileWithFlags(path, entry, regularReadFlags)
}

func openRegularFileWithFlags(path string, entry fs.DirEntry, flags int) (*os.File, int64, error) {
	var mode fs.FileMode
	if entry != nil && entry.Type()&os.ModeSymlink == 0 {
		mode = entry.Type()
	} else {
		info, err := os.Stat(path)
		if err == nil {
			mode = info.Mode()
		} else if flags&os.O_CREATE == 0 || !os.IsNotExist(err) {
			return nil, 0, err
		}
	}
	if !mode.IsRegular() {
		return nil, 0, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.OpenFile(path, flags, 0o644)
	if err != nil {
		return nil, 0, err
	}
	// Check the descriptor before reading or truncating: a FIFO may have
	// replaced the path since the initial check.
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", path)
	}
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, info.Size(), nil
}

func writeRegularFile(path string, data []byte) error {
	f, _, err := openRegularFileWithFlags(path, nil, regularWriteFlags)
	if err != nil {
		return err
	}
	if err = f.Truncate(0); err == nil {
		_, err = f.Write(data)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

func readRegularFile(path string) ([]byte, error) {
	f, size, err := openRegularFile(path, nil)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Reserve room for the EOF probe without trusting an arbitrary
	// file size (e.g. sparse files). Larger files grow as they are read.
	var buf bytes.Buffer
	buf.Grow(int(min(max(size, 0), 8<<20)) + bytes.MinRead)
	_, err = buf.ReadFrom(f)
	return buf.Bytes(), err
}

// ReadFile returns up to maxChars of a file's contents. A truncated read reports
// how much was shown, the file's total size in chars and lines, and the exact
// start line to continue from — so the model can page instead of stalling.
func ReadFile(path string, maxChars int) (string, error) {
	if maxChars <= 0 {
		maxChars = readFileDefaultChars
	}
	f, size, err := openRegularFile(path, nil)
	note := ""
	if err != nil && os.IsNotExist(err) {
		switch matches := resolveNear(path); len(matches) {
		case 0:
			return "", err
		case 1:
			// Unambiguous: serve the resolved file (flagged) instead of burning a
			// model round-trip on the ENOENT.
			note = fmt.Sprintf("# note: %s not found; reading %s instead\n", path, matches[0])
			f, size, err = openRegularFile(matches[0], nil)
		default:
			return "", fmt.Errorf("%s", notFoundHint(path, matches))
		}
	}
	if err != nil {
		return "", err
	}
	// The note stays outside the truncation math so the resume line is exact.
	defer f.Close()
	var prefix bytes.Buffer
	prefix.Grow(int(min(max(size, 0), int64(maxChars), 8<<20)) + bytes.MinRead)
	// Look ahead by one line ending (LF or CRLF) to detect a complete line.
	if _, err := prefix.ReadFrom(io.LimitReader(f, min(int64(maxChars), math.MaxInt64-2)+2)); err != nil {
		return "", err
	}
	s := prefix.Bytes()
	if len(s) <= maxChars {
		return note + string(s), nil
	}
	shown := s[:maxChars]
	cut := bytes.LastIndexByte(s[:maxChars+1], '\n')
	if bytes.HasPrefix(s[maxChars:], []byte("\r\n")) {
		cut = maxChars
	}
	partial := cut < 0
	shownLines := 1
	if !partial {
		shown = s[:cut]
		shownLines += bytes.Count(shown, []byte("\n"))
	}
	outline, totalLines, totalBytes, err := scanOutline(io.MultiReader(bytes.NewReader(s), f), shownLines)
	if err != nil {
		return "", err
	}
	if partial {
		// Line ranges cannot resume mid-line. Keep a valid UTF-8 prefix and
		// point back to the first line so the rest of it isn't skipped.
		for len(shown) > 0 && !utf8.RuneStart(s[len(shown)]) {
			shown = shown[:len(shown)-1]
		}
		return fmt.Sprintf("%s%s\n…[truncated: %d of %d bytes (partial line 1 of %d). Read the full line with read_file end=1 start=1]%s",
			note, shown, len(shown), totalBytes, totalLines, outline), nil
	} else if totalLines == shownLines {
		return note + string(shown) + "\n…[truncated: only the final newline was omitted]", nil
	}
	return fmt.Sprintf("%s%s\n…[truncated: %d of %d chars (lines 1-%d of %d). Read only the part you need with read_file start/end; to page on, start=%d]%s",
		note, shown, len(shown), totalBytes, shownLines, totalLines, shownLines+1, outline), nil
}

// outlineKeyword checks the first token only. An ASCII regexp word boundary
// splits valid identifiers such as class名 and function$helper.
func outlineKeyword(line []byte, nested bool) bool {
	if len(line) == 0 {
		return false
	}
	if line[0] == '#' && !nested {
		i := 1
		for i < len(line) && i < 3 && line[i] == '#' {
			i++
		}
		return i < len(line) && (line[i] == ' ' || line[i] == '\t')
	}
	if line[0] < 'a' || line[0] > 'z' {
		return false
	}
	if nested && line[0] != 'a' && line[0] != 'c' && line[0] != 'd' && line[0] != 'f' && line[0] != 'p' {
		return false
	}
	i := 1
	for i < len(line) && line[i] >= 'a' && line[i] <= 'z' {
		if i >= len("interface") {
			return false
		}
		i++
	}
	space := i < len(line) && (line[i] == ' ' || line[i] == '\t')
	if i < len(line) && !space {
		c := line[i]
		if c >= utf8.RuneSelf || c == '_' || c == '$' || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			return false
		}
	}
	switch string(line[:i]) {
	case "async":
		if !space {
			return false
		}
		body := bytes.TrimLeft(line[i:], " \t")
		return followedBySpace(body, "def") || followedBySpace(body, "function")
	case "pub":
		if !nested {
			return true
		}
		body := bytes.TrimPrefix(line[i:], []byte("(crate)"))
		return len(body) > 0 && (body[0] == ' ' || body[0] == '\t') && followedBySpace(bytes.TrimLeft(body, " \t"), "fn")
	case "def", "fn", "class":
		return !nested || space
	case "func", "function", "type", "typedef", "var", "const", "interface", "struct", "enum", "impl", "export", "module", "package":
		return !nested
	}
	return false
}

func followedBySpace(line []byte, word string) bool {
	return len(line) > len(word) && string(line[:len(word)]) == word && (line[len(word)] == ' ' || line[len(word)] == '\t')
}

// Count the entire file but only examine the first fragment of a long line.
// Selected declarations must not retain the reader's reusable buffer.
func scanOutline(r io.Reader, after int) (string, int, int64, error) {
	// Top-level declarations get the budget first, nested methods fill the
	// rest: a 100-method class must not crowd out the declarations after it.
	const budget = 60
	type declaration struct {
		number int
		text   []byte
	}
	// Count every match for the footer, but keep only candidates that
	// could still appear in the outline. Avoid a slice for every line.
	top, nested := make([]declaration, 0, budget), make([]declaration, 0, budget)
	number, total := 0, 0
	// Carry at most the display limit plus one lookahead byte across reads.
	const preview = 121
	var size int64
	buf := make([]byte, 64<<10)
	pending := 0
	for {
		n, err := r.Read(buf[pending:])
		size += int64(n)
		if err != nil && err != io.EOF {
			return "", 0, 0, err
		}
		block := buf[:pending+n]
		for len(block) > 0 {
			var line []byte
			if i := bytes.IndexByte(block, '\n'); i >= 0 {
				line, block = block[:i], block[i+1:]
			} else if err == io.EOF {
				line, block = block, nil
			} else {
				break
			}
			number++
			if number <= after || len(line) == 0 {
				continue
			}
			// Skip punctuation and comments before scanning the token.
			c := line[0]
			if c != ' ' && c != '\t' && c != '#' && (c < 'a' || c > 'z') {
				continue
			}
			indent := 0
			for indent < len(line) && indent <= 8 && (line[indent] == ' ' || line[indent] == '\t') {
				indent++
			}
			if indent > 8 || !outlineKeyword(line[indent:], indent > 0) {
				continue
			}
			if indent > 0 {
				if len(top)+len(nested) < budget {
					nested = append(nested, declaration{number, bytes.Clone(line[:min(len(line), preview)])})
				}
			} else if len(top) < budget {
				top = append(top, declaration{number, bytes.Clone(line[:min(len(line), preview)])})
			}
			total++
		}
		if err == io.EOF {
			break
		}
		pending = copy(buf[:preview], block)
	}
	if total == 0 {
		return "", number, size, nil
	}
	pick := append(top, nested[:min(budget-len(top), len(nested))]...)
	more := total - len(pick)
	sort.Slice(pick, func(i, j int) bool { return pick[i].number < pick[j].number })
	var b strings.Builder
	for _, decl := range pick {
		l := decl.text
		fmt.Fprintf(&b, "\n  %d: ", decl.number)
		if len(l) > 120 {
			end := 120
			for end > 0 && !utf8.RuneStart(l[end]) {
				end--
			}
			b.Write(l[:end])
			b.WriteString("…")
		} else {
			b.Write(bytes.TrimRight(l, " {"))
		}
	}
	if more > 0 {
		fmt.Fprintf(&b, "\n  … %d more — grep -n for the one you need", more)
	}
	return "\nDeclarations further down (line: declaration):" + b.String(), number, size, nil
}

// ReadFileLines returns lines [start,end] (1-based, inclusive) with cat -n style
// numbering and a header carrying the total line count so the caller can page.
// start<=0 defaults to 1; end<=0 or past EOF defaults to the last line.
func ReadFileLines(path string, start, end int) (string, error) {
	if end > 0 && start > end {
		return "", fmt.Errorf("read_file: start=%d exceeds end=%d; use a 1-based inclusive range", start, end)
	}
	f, size, err := openRegularFile(path, nil)
	if err != nil && os.IsNotExist(err) {
		if matches := resolveNear(path); len(matches) == 1 {
			path = matches[0] // unambiguous — the header below shows the real path
			f, size, err = openRegularFile(path, nil)
		} else if len(matches) > 1 {
			return "", fmt.Errorf("%s", notFoundHint(path, matches))
		}
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	start = max(start, 1)
	data, total, err := readWindow(f, size, start, end)
	if err != nil {
		return "", err
	}
	if end <= 0 || end > total {
		end = total
	}
	if total == 0 {
		return fmt.Sprintf("# %s (empty)", path), nil
	}
	if start > total {
		return fmt.Sprintf("# %s has %d lines; start %d is past EOF", path, total, start), nil
	}
	var b strings.Builder
	// Reserve the expected page once. The range and the number of
	// digits can be large, so bound the estimate before multiplying.
	b.Grow(min(rangeMaxChars, min(len(data), rangeMaxChars)+7*min(end-start+1, rangeMaxChars)) + len(path) + 64)
	var digits [20]byte
	fmt.Fprintf(&b, "# %s (lines %d-%d of %d)\n", path, start, end, total)
	headerLen := b.Len()
	for i := start; i <= end; i++ {
		line, rest, _ := bytes.Cut(data, []byte("\n"))
		data = rest
		number := strconv.AppendInt(digits[:0], int64(i), 10)
		// Never split the first requested line. Defer later lines that would
		// overflow the page, even if they are the last in the requested range.
		if i > start && b.Len()+max(6, len(number))+2+len(line) > rangeMaxChars {
			header := fmt.Sprintf("# %s (lines %d-%d of %d)\n", path, start, i-1, total)
			resume := fmt.Sprintf("…[range truncated at line %d of requested %d-%d. Continue with start=%d]", i-1, start, end, i)
			return header + b.String()[headerLen:] + resume, nil
		}
		if len(number) < 6 {
			b.WriteString("      "[:6-len(number)])
		}
		b.Write(number)
		b.WriteByte('\t')
		b.Write(line)
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// readWindow counts every line for the header, but only buffers the requested
// window. Only the first requested line may exceed the page budget.
func readWindow(r io.Reader, size int64, start, end int) ([]byte, int, error) {
	buf := make([]byte, min(max(size, 512), 64<<10))
	var data []byte
	total := 0
	partial, done := false, false
	for {
		n, err := r.Read(buf)
		if n > 0 {
			block := buf[:n]
			partial = block[n-1] != '\n'
			line := total + 1
			total += bytes.Count(block, []byte("\n"))
			if !done && total+1 >= start && (end <= 0 || line <= end) {
				for ; line < start; line++ {
					block = block[bytes.IndexByte(block, '\n')+1:]
				}
				// Copy the selected span once per block. Once a later line
				// crosses the budget, its prefix is enough to defer it.
				take := 0
				for take < len(block) {
					i := bytes.IndexByte(block[take:], '\n')
					if i < 0 {
						take = len(block)
						if line > start && len(data)+take >= rangeMaxChars {
							done = true
						}
						break
					}
					take += i + 1
					if line == end || len(data)+take >= rangeMaxChars {
						done = true
						break
					}
					line++
				}
				data = append(data, block[:take]...)
			}
		}
		if err == io.EOF {
			if partial {
				total++
			}
			return data, total, nil
		}
		if err != nil {
			return nil, 0, err
		}
	}
}

// editMatches counts non-overlapping replacements for replace_all, but checks
// every possible start for uniqueness: "aba" occurs twice in "ababa".
// The second result describes ambiguity for a single replacement.
func editMatches(text, search string) (int, string) {
	first := strings.Index(text, search)
	if first < 0 {
		return 0, ""
	}
	end := first + len(search)
	if n := 1 + strings.Count(text[end:], search); n > 1 {
		return n, fmt.Sprintf("%d times", n)
	}
	// A second match can now only start inside the first one.
	limit := min(len(text), end+len(search)-1)
	if strings.Contains(text[first+1:limit], search) {
		return 1, "multiple times"
	}
	return 1, ""
}

// EditFile replaces oldStr with newStr in the file. When replaceAll is false it
// requires oldStr to occur exactly once (errors on 0 or >1 matches) so edits are
// unambiguous; with replaceAll it replaces every occurrence.
// editPlan validates an edit and computes (before, after) WITHOUT writing — the
// single source of truth for both EditFile (write) and EditFilePreview (diff gate),
// so the four error conditions and the replacement semantics can never drift.
//
// A search with no exact occurrence goes through looseReplace: a safe
// normalization (read_file's line-number gutter, trailing whitespace) is
// applied and reported in note; otherwise the error carries a hint.
func editPlan(path, oldStr, newStr string, replaceAll bool) (before, after string, n int, note string, err error) {
	if err := ConfineWrite(path); err != nil {
		return "", "", 0, "", err
	}
	if oldStr == "" {
		return "", "", 0, "", fmt.Errorf("old_string must not be empty")
	}
	if oldStr == newStr {
		return "", "", 0, "", fmt.Errorf("old_string and new_string are identical")
	}
	data, rerr := readRegularFile(path)
	if rerr != nil {
		// Suggest near-matches but NEVER silently edit a different file than the
		// one named — an edit must stay exactly where the model pointed it.
		if os.IsNotExist(rerr) {
			if hint := notFoundHint(path, resolveNear(path)); hint != "" {
				return "", "", 0, "", fmt.Errorf("%s (pass the correct path explicitly)", hint)
			}
		}
		return "", "", 0, "", rerr
	}
	before = string(data)
	n, ambiguity := editMatches(before, oldStr)
	switch {
	case n == 0:
		out, how, ok, hint := looseReplace(before, oldStr, newStr)
		if !ok {
			return "", "", 0, "", missError("old_string", path, hint)
		}
		if out == before {
			return "", "", 0, "", fmt.Errorf("old_string and new_string differ only in whitespace the file does not have, so nothing would change in %s", path)
		}
		return before, out, 1, how, nil
	case ambiguity != "" && !replaceAll:
		return "", "", 0, "", fmt.Errorf("old_string occurs %s in %s; add surrounding context to make it unique, or set replace_all=true", ambiguity, path)
	}
	if replaceAll {
		after = strings.ReplaceAll(before, oldStr, newStr)
	} else {
		after = strings.Replace(before, oldStr, newStr, 1)
	}
	return before, after, n, "", nil
}

func EditFile(path, oldStr, newStr string, replaceAll bool) (string, error) {
	before, after, n, note, err := editPlan(path, oldStr, newStr, replaceAll)
	if err != nil {
		return "", err
	}
	if err := writeRegularFile(path, []byte(after)); err != nil {
		return "", err
	}
	if note != "" {
		note = "; " + note
	}
	// Report the bytes just written. Line-based grep strips the CR and
	// cannot reliably verify a Windows edit for the worker.
	if crlf := strings.Count(after, "\r\n"); crlf > 0 {
		if crlf == strings.Count(after, "\n") && crlf == strings.Count(after, "\r") {
			note += fmt.Sprintf("; wrote %d CRLF line endings", crlf)
		} else {
			note += "; mixed line endings (CRLF and unpaired CR or LF)"
		}
	}
	return fmt.Sprintf("edited %s (%d replacement(s)%s)%s", path, n, note, whereChanged(before, after)), nil
}

// whereChanged tells the model where an edit landed in a large file and how
// long the file is now — the line numbers it holds from earlier reads are
// stale after any insert or delete. Small files say nothing (a few hundred
// lines are read whole anyway).
func whereChanged(before, after string) string {
	total := lineCount(after)
	if total < whereMinLines {
		return ""
	}
	i := 0
	for i < len(before) && i < len(after) && before[i] == after[i] {
		i++
	}
	at := strings.Count(after[:i], "\n") + 1
	return fmt.Sprintf(" — first change at line %d; the file now has %d lines (was %d)", at, total, lineCount(before))
}

// whereMinLines is the file size from which edit results report positions.
const whereMinLines = 200

func lineCount(s string) int {
	n := strings.Count(s, "\n")
	if s != "" && !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// CheckShrink refuses to overwrite a large existing file with content a
// fraction of its size: a model that saw only the 12k-char head of a
// 5000-line file and "rewrites" it, or starts a "write it in parts" recipe on
// an existing file, silently destroys the rest. Valid-but-short content
// passes every parse check, so this is the only place it is caught. An
// intentional rewrite passes overwrite=true.
func CheckShrink(path, content string) error {
	if ConfineWrite(path) != nil {
		return nil // WriteFile reports the guardrail itself
	}
	data, err := readRegularFile(path)
	if err != nil {
		return nil // new file (or unreadable: WriteFile reports that)
	}
	old, now := lineCount(string(data)), lineCount(content)
	if old < shrinkMinLines || now*2 >= old {
		return nil
	}
	// The bypass (overwrite=true) is deliberately not named here: cheap models
	// act on the last clause, and would resend the same truncated content with it.
	return fmt.Errorf("refusing to overwrite %s: it has %d lines and your content has %d, so most of the file would be lost (nothing was written). "+
		"Change the existing file with edit_file or apply_patch instead: grep -n the spot, read_file that range, edit those lines", path, old, now)
}

// shrinkMinLines is the size from which CheckShrink guards a file.
const shrinkMinLines = 300

// EditFilePreview computes an edit's before/after with the SAME validation/errors as
// EditFile but writes nothing — the diff-preview gate uses it to show, then faithfully
// apply (via EditFile) the identical change.
func EditFilePreview(path, oldStr, newStr string, replaceAll bool) (before, after string, err error) {
	before, after, _, _, err = editPlan(path, oldStr, newStr, replaceAll)
	return before, after, err
}

// WriteFilePreview returns the current content (before; "" for a new file), the
// proposed content (after), and whether the file is new — for the diff gate.
// Confined like WriteFile so the gate never previews (and a human never
// approves) a write the apply path would then deny.
func WriteFilePreview(path, content string) (before, after string, isNew bool, err error) {
	if err := ConfineWrite(path); err != nil {
		return "", "", false, err
	}
	data, rerr := readRegularFile(path)
	if rerr != nil {
		if os.IsNotExist(rerr) {
			return "", content, true, nil
		}
		return "", "", false, rerr
	}
	return string(data), content, false, nil
}

// AppendFile adds content to the end of path (creating it if missing) through
// WriteFile, so the same confinement and shadow-package checks apply to the
// resulting file.
func AppendFile(path, content string) (string, error) {
	if err := ConfineWrite(path); err != nil {
		return "", err
	}
	data, err := readRegularFile(path)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if _, err := WriteFile(path, string(data)+content); err != nil {
		return "", err
	}
	return fmt.Sprintf("appended %d bytes to %s (now %d bytes)", len(content), path, len(data)+len(content)), nil
}

// WriteFile writes content to path, creating parent directories and overwriting.
func WriteFile(path, content string) (string, error) {
	if err := ConfineWrite(path); err != nil {
		return "", err
	}
	if err := checkShadowPackage(path, content); err != nil {
		return "", err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
	}
	if err := writeRegularFile(path, []byte(content)); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), path), nil
}
