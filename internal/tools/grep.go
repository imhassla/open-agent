package tools

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Glob supports ** as a whole path component matching zero or more
// directories. Keep ordinary patterns on filepath.Glob.
func Glob(pattern string) ([]string, error) {
	parts := strings.Split(filepath.ToSlash(pattern), "/")
	first := slices.Index(parts, "**")
	if first < 0 {
		return filepath.Glob(pattern)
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
			return nil, err
		}
	}
	roots, err := filepath.Glob(filepath.FromSlash(prefix))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if p == root && strings.ContainsAny(filepath.Base(prefix), "*?[") {
					return skipNoise("", p, d)
				}
				return skipNoise(root, p, d)
			}
			if ok, _ := filepath.Match(base, d.Name()); !ok || p == root {
				return nil
			}
			// The common **/*.go case needs only a basename check.
			if len(tail) == 2 {
				out = append(out, p)
				return nil
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			if matchRecursive(tail, strings.Split(filepath.ToSlash(rel), "/")) {
				out = append(out, p)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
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

	var b strings.Builder
	var skipped []string
	count := 0
	// WalkDir visits files serially. Keep both buffers local to this
	// search and reset the reader before inspecting each new file.
	br := bufio.NewReaderSize(nil, 64<<10)
	scanBuf := make([]byte, 64<<10)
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
		sc := bufio.NewScanner(br)
		sc.Buffer(scanBuf, 1024*1024)
		ln := 0
		for sc.Scan() {
			ln++
			if ln%256 == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			raw := sc.Bytes()
			loc := re.FindIndex(raw)
			if loc == nil {
				continue
			}
			if binary {
				fmt.Fprintf(&b, "%s: binary file matches (first at line %d; use strings/xxd/tshark to look inside)\n", p, ln)
			} else {
				line := grepPreview(raw, loc[0], loc[1])
				fmt.Fprintf(&b, "%s:%d:%s\n", p, ln, line)
			}
			count++
			if count >= max || b.Len() >= grepTotalMax {
				return filepath.SkipAll
			}
			if binary {
				break
			}
		}
		if err := sc.Err(); err != nil {
			skipped = append(skipped, fmt.Sprintf("%s: scan stopped: %v", p, err))
		}
		return nil
	})
	if walkErr != nil && walkErr != filepath.SkipAll {
		return "", walkErr
	}
	if count == 0 && len(skipped) == 0 {
		return "(no matches)", nil
	}
	res := "(no matches)"
	if count > 0 {
		res = strings.TrimRight(b.String(), "\n")
	}
	if count >= max {
		res += fmt.Sprintf("\n…[capped at %d matches]", max)
	} else if b.Len() >= grepTotalMax {
		res += fmt.Sprintf("\n…[output capped at %d KB after %d matches — narrow the pattern or the path]", grepTotalMax>>10, count)
	}
	if len(skipped) > 0 {
		res += "\n…[warnings]"
		for _, s := range skipped {
			res += "\n" + s
		}
	}
	return res, nil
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
		for start > 0 && start < len(raw) && !utf8.RuneStart(raw[start]) {
			start--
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
	name := d.Name()
	if strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" {
		return filepath.SkipDir
	}
	return nil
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
