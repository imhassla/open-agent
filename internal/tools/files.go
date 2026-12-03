package tools

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// goPackageClause extracts the package name from Go source ("" if none found).
func goPackageClause(src string) string {
	for _, line := range strings.SplitN(src, "\n", 60) {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "package "); ok {
			return strings.TrimSpace(strings.SplitN(rest, "//", 2)[0])
		}
	}
	return ""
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
	pkg := goPackageClause(content)
	if pkg == "" || pkg == "main" {
		return nil
	}
	dir := filepath.Dir(path)
	if existing, _ := filepath.Glob(filepath.Join(dir, "*.go")); len(existing) > 0 {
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
		files, _ := filepath.Glob(filepath.Join(up, "*.go"))
		for _, f := range files {
			src, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			if goPackageClause(string(src)) == pkg {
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
	if pys, _ := filepath.Glob(filepath.Join(dir, base, "*.py")); len(pys) > 0 {
		return fmt.Errorf("package directory %s already exists — add your code inside it (e.g. %s), not as a sibling module %s that shadows the package on import",
			filepath.Join(dir, base), filepath.Join(dir, base, "<file>.py"), filepath.Base(path))
	}
	// The remaining cases only apply to a FRESH directory (no .py files yet).
	if existing, _ := filepath.Glob(filepath.Join(dir, "*.py")); len(existing) > 0 {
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
		if pys, _ := filepath.Glob(filepath.Join(parent, "*.py")); len(pys) > 0 {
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
	pkgOf := map[string]string{} // dir → Go package name (from its first parsable .go file)
	pyDirs := map[string]bool{}  // dirs containing .py files
	var dirs []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		n := d.Name()
		if p != root && (n == ".git" || n == "node_modules" || n == "vendor" || n == "__pycache__" || strings.HasPrefix(n, ".")) {
			return filepath.SkipDir
		}
		if pys, _ := filepath.Glob(filepath.Join(p, "*.py")); len(pys) > 0 {
			pyDirs[p] = true
		}
		files, _ := filepath.Glob(filepath.Join(p, "*.go"))
		for _, f := range files {
			src, rerr := os.ReadFile(f)
			if rerr != nil {
				continue
			}
			if pkg := goPackageClause(string(src)); pkg != "" && pkg != "main" {
				pkgOf[p] = pkg
				dirs = append(dirs, p)
				break
			}
		}
		return nil
	})
	var pyOut []string
	for dir := range pyDirs {
		// X.py beside package dir X/.
		mods, _ := filepath.Glob(filepath.Join(dir, "*.py"))
		for _, m := range mods {
			base := strings.TrimSuffix(filepath.Base(m), ".py")
			if pyDirs[filepath.Join(dir, base)] {
				rel, _ := filepath.Rel(root, m)
				pyOut = append(pyOut, fmt.Sprintf("%s (module shadows sibling package %s/)", rel, base))
			}
		}
		// Nested same-named pkg/pkg/.
		parent := filepath.Dir(dir)
		if filepath.Base(parent) == filepath.Base(dir) && pyDirs[parent] {
			rel, _ := filepath.Rel(root, dir)
			pyOut = append(pyOut, fmt.Sprintf("%s (nested same-named Python package)", rel))
		}
	}
	sort.Strings(pyOut)
	var out []string
	for _, dir := range dirs {
		for up := filepath.Dir(dir); len(up) >= len(root); up = filepath.Dir(up) {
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

// ReadFile returns up to maxChars of a file's contents. A truncated read reports
// how much was shown, the file's total size in chars and lines, and the exact
// start line to continue from — so the model can page instead of stalling.
func ReadFile(path string, maxChars int) (string, error) {
	if maxChars <= 0 {
		maxChars = readFileDefaultChars
	}
	data, err := os.ReadFile(path)
	note := ""
	if err != nil && os.IsNotExist(err) {
		switch matches := resolveNear(path); len(matches) {
		case 0:
			return "", err
		case 1:
			// Unambiguous: serve the resolved file (flagged) instead of burning a
			// model round-trip on the ENOENT.
			note = fmt.Sprintf("# note: %s not found; reading %s instead\n", path, matches[0])
			data, err = os.ReadFile(matches[0])
		default:
			return "", fmt.Errorf("%s", notFoundHint(path, matches))
		}
	}
	if err != nil {
		return "", err
	}
	// The note stays outside the truncation math so the resume line is exact.
	s := string(data)
	if len(s) <= maxChars {
		return note + s, nil
	}
	shown := s[:maxChars]
	// Cut at the last full line so the continuation start is exact.
	if i := strings.LastIndexByte(shown, '\n'); i > 0 {
		shown = shown[:i]
	}
	shownLines := strings.Count(shown, "\n") + 1
	totalLines := strings.Count(s, "\n")
	if len(s) > 0 && !strings.HasSuffix(s, "\n") {
		totalLines++
	}
	return fmt.Sprintf("%s%s\n…[truncated: %d of %d chars (lines 1-%d of %d). Read only the part you need with read_file start/end; to page on, start=%d]%s",
		note, shown, len(shown), len(s), shownLines, totalLines, shownLines+1, outlineAfter(s, shownLines)), nil
}

// declRe matches a top-level declaration line in common languages.
var declRe = regexp.MustCompile(`^(func|type|var|const|class|def|async def|interface|struct|enum|impl|fn|pub |export |module|package|#{1,3} )`)

// outlineAfter lists the top-level declarations after line `after` (1-based)
// with their line numbers — the map a truncated read gives the model instead
// of the rest of the file.
func outlineAfter(s string, after int) string {
	var b strings.Builder
	n := 0
	for i, l := range strings.Split(s, "\n") {
		if i < after || !declRe.MatchString(l) {
			continue
		}
		if n == 60 {
			b.WriteString("\n  …")
			break
		}
		if len(l) > 120 {
			l = l[:120] + "…"
		}
		fmt.Fprintf(&b, "\n  %d: %s", i+1, strings.TrimRight(l, " {"))
		n++
	}
	if n == 0 {
		return ""
	}
	return "\nDeclarations further down (line: declaration):" + b.String()
}

// ReadFileLines returns lines [start,end] (1-based, inclusive) with cat -n style
// numbering and a header carrying the total line count so the caller can page.
// start<=0 defaults to 1; end<=0 or past EOF defaults to the last line.
func ReadFileLines(path string, start, end int) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil && os.IsNotExist(err) {
		if matches := resolveNear(path); len(matches) == 1 {
			path = matches[0] // unambiguous — the header below shows the real path
			data, err = os.ReadFile(path)
		} else if len(matches) > 1 {
			return "", fmt.Errorf("%s", notFoundHint(path, matches))
		}
	}
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(data), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1] // drop the empty element after a trailing newline
	}
	total := len(lines)
	if start <= 0 {
		start = 1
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
	fmt.Fprintf(&b, "# %s (lines %d-%d of %d)\n", path, start, end, total)
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "%6d\t%s\n", i, lines[i-1])
		// A range read is bounded too: start=1 on a huge file must not dump the
		// whole file into the context. The marker names the exact resume line.
		if b.Len() > rangeMaxChars && i < end {
			fmt.Fprintf(&b, "…[range truncated at line %d of requested %d-%d. Continue with start=%d]", i, start, end, i+1)
			break
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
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
	data, rerr := os.ReadFile(path)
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
	n = strings.Count(before, oldStr)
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
	case n > 1 && !replaceAll:
		return "", "", 0, "", fmt.Errorf("old_string occurs %d times in %s; add surrounding context to make it unique, or set replace_all=true", n, path)
	}
	if replaceAll {
		after = strings.ReplaceAll(before, oldStr, newStr)
	} else {
		after = strings.Replace(before, oldStr, newStr, 1)
	}
	return before, after, n, "", nil
}

func EditFile(path, oldStr, newStr string, replaceAll bool) (string, error) {
	_, after, n, note, err := editPlan(path, oldStr, newStr, replaceAll)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(after), 0o644); err != nil {
		return "", err
	}
	if note != "" {
		return fmt.Sprintf("edited %s (%d replacement(s); %s)", path, n, note), nil
	}
	return fmt.Sprintf("edited %s (%d replacement(s))", path, n), nil
}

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
	data, rerr := os.ReadFile(path)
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
	data, err := os.ReadFile(path)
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
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), path), nil
}
