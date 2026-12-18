package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode/utf8"
)

// Glob supports ** as a whole path component matching zero or more
// directories. Keep ordinary patterns on filepath.Glob.
func Glob(pattern string) ([]string, error) {
	var matches []string
	err := walkGlob(context.Background(), pattern, func(p string) error {
		matches = append(matches, p)
		return nil
	})
	return matches, err
}

// GlobPage bounds the tool response, leaving the full Glob API intact.
// Stop at the first omitted match so a full final page needs no extra call.
func GlobPage(ctx context.Context, pattern string, offset int) (string, error) {
	const limit = 32 << 10
	if offset < 0 {
		return "", fmt.Errorf("glob offset must be non-negative")
	}
	full := errors.New("glob page full")
	var b strings.Builder
	seen := 0
	err := walkGlob(ctx, pattern, func(p string) error {
		if seen < offset {
			seen++
			return nil
		}
		if b.Len()+len(p)+1 > limit-96 {
			if b.Len() == 0 {
				return fmt.Errorf("glob path exceeds page limit")
			}
			return full
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p)
		seen++
		return nil
	})
	switch err {
	case full:
		fmt.Fprintf(&b, "\n…[more matches; narrow the pattern or continue with offset=%d]", seen)
	case nil:
		if b.Len() == 0 {
			return "(no matches)", nil
		}
	default:
		return "", err
	}
	return b.String(), nil
}

func walkGlob(ctx context.Context, pattern string, visit func(string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parts := strings.Split(filepath.ToSlash(pattern), "/")
	first := slices.Index(parts, "**")
	if first < 0 {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return err
		}
		for _, p := range matches {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(p); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	// Expand any wildcard directories before the recursive portion once.
	prefix := strings.Join(parts[:first], "/")
	if prefix == "" {
		prefix = "."
		if first > 0 {
			prefix = "/"
		}
	}
	tail := parts[first:]
	if tail[len(tail)-1] == "**" {
		tail = append(tail, "*")
	}
	base := tail[len(tail)-1]
	for _, part := range tail {
		if _, err := filepath.Match(part, ""); err != nil {
			return err
		}
	}
	roots, err := filepath.Glob(filepath.FromSlash(prefix))
	if err != nil {
		return err
	}
	// Check every expanded directory, including wildcard ancestors of
	// a literal directory (*/pkg/**). Explicit roots remain searchable.
	components := strings.Split(filepath.ToSlash(filepath.Clean(prefix)), "/")
rootsLoop:
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir := root
		for i := len(components) - 1; i >= 0; i-- {
			if strings.ContainsAny(components[i], "*?[") && noiseDir(filepath.Base(dir)) {
				continue rootsLoop
			}
			dir = filepath.Dir(dir)
		}
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return nil
			}
			if d.IsDir() {
				return skipNoise(root, p, d)
			}
			if ok, _ := filepath.Match(base, d.Name()); !ok || p == root {
				return nil
			}
			// The common **/*.go case needs only a basename check.
			if len(tail) == 2 {
				return visit(p)
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			if matchRecursive(tail, strings.Split(filepath.ToSlash(rel), "/")) {
				return visit(p)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Try the shortest expansion first. On a mismatch only the latest **
// needs to absorb another component, avoiding recursive branching.
func matchRecursive(pattern, path []string) bool {
	i, j, star, retry := 0, 0, -1, 0
	for j < len(path) {
		if i < len(pattern) {
			if pattern[i] == "**" {
				star, retry = i, j
				i++
				continue
			}
			if ok, _ := filepath.Match(pattern[i], path[j]); ok {
				i++
				j++
				continue
			}
		}
		if star < 0 {
			return false
		}
		retry++
		i, j = star+1, retry
	}
	for i < len(pattern) && pattern[i] == "**" {
		i++
	}
	return i == len(pattern)
}

// Grep output bounds: grep results stay in the context like any tool result,
// and one match in a minified bundle (a 400 KB line) or a binary file used
// to flood it for the rest of a long run.
const (
	grepLineMax  = 300
	grepTotalMax = 32 << 10
)

// A normal line search strips the CR in CRLF. If a pattern explicitly
// requests a carriage return, also allow it to match that byte. Inspect
// parsed literals so escaped backslashes and wildcards keep their meaning.
func grepRequestsCR(pattern string) bool {
	if !strings.ContainsAny(pattern, "\r\\") {
		return false
	}
	expr, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return false
	}
	var hasCR func(*syntax.Regexp) bool
	hasCR = func(r *syntax.Regexp) bool {
		switch r.Op {
		case syntax.OpLiteral:
			return slices.Contains(r.Rune, '\r')
		case syntax.OpCharClass:
			// The parser also folds alternatives like \r|x into classes.
			// Only count standalone CR entries, not ranges like those in \s.
			for i := 0; i < len(r.Rune); i += 2 {
				if r.Rune[i] == '\r' && r.Rune[i+1] == '\r' {
					return true
				}
			}
			return false
		}
		return slices.ContainsFunc(r.Sub, hasCR)
	}
	return hasCR(expr)
}

// Grep walks root and returns up to max "path:line:text" matches of the regex,
// skipping VCS/dependency noise directories. A binary file (a NUL byte in its
// first 8 KB: a pcap, a core dump) is reported as matching, not dumped; long
// lines and the whole output are capped.
func Grep(ctx context.Context, pattern, root string, max int) (string, error) {
	if max <= 0 {
		max = 100
	}
	if root == "" {
		root = "."
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("invalid regex: %w", err)
	}

	// Only optimize plain text. LiteralPrefix may also report an anchored
	// regexp as complete. Invalid input bytes match RuneError in regexps.
	exact := regexp.QuoteMeta(pattern) == pattern && !strings.ContainsRune(pattern, utf8.RuneError)
	needle := []byte(pattern)
	requestsCR := grepRequestsCR(pattern)

	var b strings.Builder
	var skipped []string
	warningCount := 0
	count := 0
	// Reserve space for the cap notice and warning count. Keep the
	// boundary of the last complete match so a path is never split.
	const matchLimit = grepTotalMax - 192
	lastComplete := 0
	capped := false
	// WalkDir visits files serially. Keep both buffers local to this
	// search and reset the reader before inspecting each new file.
	br := bufio.NewReaderSize(nil, 64<<10)
	var scratch bytes.Buffer
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if p == root {
				return err
			}
			return nil
		}
		if d.IsDir() {
			return skipNoise(root, p, d)
		}
		f, _, err := openRegularFile(p, d)
		if err != nil {
			if p == root {
				return err
			}
			return nil
		}
		defer f.Close()
		br.Reset(f)
		head, _ := br.Peek(8 << 10)
		binary := bytes.IndexByte(head, 0) >= 0
		for ln := 1; ; ln++ {
			if ln%256 == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			raw, oversized, err := grepLine(ctx, br, &scratch)
			if err == io.EOF {
				break
			}
			if err != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil || oversized {
				warningCount++
				if len(skipped) < 10 {
					if err != nil {
						skipped = append(skipped, fmt.Sprintf("%s: scan stopped: %v", p, err))
					} else {
						skipped = append(skipped, fmt.Sprintf("%s: skipped line %d (at least 1 MiB)", p, ln))
					}
				}
				if err != nil {
					break
				}
				continue
			}
			line := raw
			if len(raw) > 0 && raw[len(raw)-1] == '\r' {
				line = raw[:len(raw)-1]
			}
			var first, end int
			if exact {
				if requestsCR {
					line = raw
				}
				first = bytes.Index(line, needle)
				if first < 0 {
					continue
				}
				end = first + len(needle)
			} else {
				loc := re.FindIndex(line)
				if loc == nil && requestsCR && len(raw) != len(line) {
					line = raw
					loc = re.FindIndex(line)
				}
				if loc == nil {
					continue
				}
				first, end = loc[0], loc[1]
			}
			if binary {
				fmt.Fprintf(&b, "%s: binary file matches (first at line %d; use strings/xxd/tshark to look inside)\n", p, ln)
			} else {
				preview := grepPreview(line, first, end)
				fmt.Fprintf(&b, "%s:%d:%s\n", p, ln, preview)
			}
			if b.Len() > matchLimit {
				capped = true
				return filepath.SkipAll
			}
			lastComplete = b.Len()
			count++
			if count >= max {
				return filepath.SkipAll
			}
			if binary {
				break
			}
		}
		return nil
	})
	if walkErr != nil && walkErr != filepath.SkipAll {
		return "", walkErr
	}
	if count == 0 && len(skipped) == 0 && !capped {
		return "(no matches)", nil
	}
	res := "(no matches)"
	if count > 0 {
		res = strings.TrimRight(b.String()[:lastComplete], "\n")
	}
	if count >= max {
		res += fmt.Sprintf("\n…[capped at %d matches]", max)
	} else if capped {
		res += fmt.Sprintf("\n…[output capped at %d KB after %d matches — narrow the pattern or the path]", grepTotalMax>>10, count)
	}
	if len(skipped) > 0 {
		// Preserve matches ahead of warnings and leave room for a
		// count even when a directory contains many oversized files.
		const reserve = 64
		res += "\n…[warnings]"
		for _, s := range skipped {
			if len(res)+1+len(s) > grepTotalMax-reserve {
				break
			}
			res += "\n" + s
			warningCount--
		}
		if warningCount > 0 {
			res += fmt.Sprintf("\n…[%d more warnings]", warningCount)
		}
	}
	return res, nil
}

// grepLine borrows short lines directly from the reader. Reuse scratch for
// longer ones and drain oversized lines without matching partial fragments.
func grepLine(ctx context.Context, br *bufio.Reader, scratch *bytes.Buffer) ([]byte, bool, error) {
	const limit = 1 << 20
	scratch.Reset()
	oversized := false
	for {
		part, err := br.ReadSlice('\n')
		switch err {
		case nil:
			part = part[:len(part)-1]
			if scratch.Len() == 0 && !oversized {
				return part, false, nil
			}
		case io.EOF:
			if len(part) == 0 && scratch.Len() == 0 && !oversized {
				return nil, false, io.EOF
			}
		case bufio.ErrBufferFull:
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
		default:
			return nil, false, err
		}
		if scratch.Len()+len(part) >= limit {
			oversized = true
		}
		if !oversized && (scratch.Len() > 0 || err == bufio.ErrBufferFull) {
			scratch.Write(part)
			part = scratch.Bytes()
		}
		if err != bufio.ErrBufferFull {
			return part, oversized, nil
		}
	}
}

// grepPreview keeps a late match in view, even on a minified line.
// Match on the original bytes so anchors and offsets survive trimming.
func grepPreview(raw []byte, first, end int) string {
	text := bytes.TrimSpace(raw)
	if len(text) <= grepLineMax {
		return string(text)
	}
	prefix := ""
	if end > grepLineMax {
		// Reserve up to a quarter of the preview for leading context.
		start := min(first, max(first-grepLineMax/4, end-grepLineMax))
		// Drop a partial context rune. Backing up can push the end of
		// an otherwise fitting match past the preview limit.
		for start < first && !utf8.RuneStart(raw[start]) {
			start++
		}
		if start > 0 {
			prefix = "…"
			text = raw[start:]
		}
	}
	// Include a lookahead byte for clipBytes without copying a huge line.
	snippet := clipBytes(string(text[:min(len(text), grepLineMax+1)]), grepLineMax)
	return fmt.Sprintf("%s%s …[line is %d bytes]", prefix, snippet, len(raw))
}

// skipNoise skips hidden dirs (except the root itself) and common dependency dirs.
func skipNoise(root, p string, d fs.DirEntry) error {
	if p == root {
		return nil
	}
	if noiseDir(d.Name()) {
		return filepath.SkipDir
	}
	return nil
}

func noiseDir(name string) bool {
	return strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor"
}

// clipBytes cuts s to at most n bytes without splitting a UTF-8 rune.
func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
