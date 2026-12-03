package agent

import (
	"context"
	"io"
	"regexp"
	"strings"
)

// CommandApproveFunc decides whether a shell command that may change things
// should run: true → run it, false → reject (nothing runs).
type CommandApproveFunc func(command string) bool

// GateCommands wraps the bash tool in reg so a command that is not plainly
// read-only (ReadOnlyCommand) asks approve BEFORE it runs — the manual mode's
// edit gate covered write_file/edit_file but a worker could still change files
// with `printf … >> main.go` or `sed -i` unasked. A nil approve is a no-op. The
// approval mutex is shared with GateEdits so a command prompt and an edit
// prompt from one step never interleave on the console.
func GateCommands(reg *Registry, approve CommandApproveFunc) {
	if approve == nil {
		return
	}
	// describe returns what the user approves for a call — "" when the call
	// needs no approval (a plainly read-only command).
	gated := map[string]func(map[string]any) string{
		"bash": func(a map[string]any) string {
			if cmd := argStr(a, "command"); !ReadOnlyCommand(cmd) {
				return cmd
			}
			return ""
		},
		// go_eval runs arbitrary Go in-process (the whole stdlib: os.WriteFile,
		// os/exec); go_replace_func rewrites a file. Both escaped the manual
		// mode's edit gate.
		"go_eval": func(a map[string]any) string { return "go_eval (runs Go code in-process):\n" + argStr(a, "code") },
		"go_replace_func": func(a map[string]any) string {
			return "go_replace_func " + argStr(a, "name") + " in " + argPath(a, "path", "file", "filename", "filepath") + ":\n" + argStr(a, "new_source")
		},
	}
	for name, describe := range gated {
		t, ok := reg.Get(name)
		if !ok {
			continue
		}
		describe := describe
		allowed := func(a map[string]any) bool {
			what := describe(a)
			if what == "" {
				return true
			}
			approvalMu.Lock()
			defer approvalMu.Unlock()
			return approve(what)
		}
		h, st := t.Handler, t.Stream
		t.Handler = func(ctx context.Context, a map[string]any) (string, error) {
			if !allowed(a) {
				return commandRejectMsg, nil
			}
			return h(ctx, a)
		}
		if st != nil {
			t.Stream = func(ctx context.Context, a map[string]any, w io.Writer) (string, error) {
				if !allowed(a) {
					return commandRejectMsg, nil
				}
				return st(ctx, a, w)
			}
		}
		reg.Register(t)
	}
}

const commandRejectMsg = "The user REJECTED this call; it was NOT run. Do not retry the same command — " +
	"revise your approach (a read-only check, or an edit through edit_file) or ask the user what they would prefer."

// ReadOnlyCommand reports whether a shell command plainly only reads, so the
// manual mode may run it unasked. Unsure → false (the caller asks): a false
// "read-only" would run a write unasked, a false "writes" costs one prompt.
//
// The command is tokenized like a shell does (quotes, operators, redirections)
// and then checked word by word against an allowlist of inspection commands
// with per-command flag rules. Anything the checks can't see through is
// refused outright: expansions ($, backticks, backslashes — `find . $X` or
// `-de”lete` must not hide a flag), subshells and grouping, here-docs and
// process substitution, environment prefixes other than locale/colour
// (GIT_EXTERNAL_DIFF=rm git diff), commands named by path (./ls), and any
// output redirection except to /dev/null or an fd duplicate (2>&1).
func ReadOnlyCommand(cmd string) bool {
	segs, ok := shellSegments(cmd)
	if !ok || len(segs) == 0 {
		return false
	}
	for _, words := range segs {
		if !readOnlySegment(words) {
			return false
		}
	}
	return true
}

// shellSegments splits cmd into simple commands (separated by ; | & && || |&
// and newlines), each a list of unquoted words. ok=false for anything the
// read-only check refuses to reason about (see ReadOnlyCommand).
func shellSegments(cmd string) (segs [][]string, ok bool) {
	if strings.TrimSpace(cmd) == "" {
		return nil, false
	}
	var words []string
	var cur strings.Builder
	inWord := false
	flushWord := func() {
		if inWord {
			words = append(words, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	endSeg := func() {
		flushWord()
		if len(words) > 0 {
			segs = append(segs, words)
			words = nil
		}
	}
	rs := []rune(cmd)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == '$' || r == '`' || r == '\\' || r == '(' || r == ')' || r == '{' || r == '}':
			return nil, false // expansion, escaping, subshell or grouping
		case r == '\'' || r == '"':
			j := i + 1
			for j < len(rs) && rs[j] != r {
				// Double quotes still expand $ and ` and honour \.
				if r == '"' && (rs[j] == '$' || rs[j] == '`' || rs[j] == '\\') {
					return nil, false
				}
				j++
			}
			if j >= len(rs) {
				return nil, false // unbalanced quote
			}
			cur.WriteString(string(rs[i+1 : j]))
			inWord = true
			i = j
		case r == ' ' || r == '\t':
			flushWord()
		case r == '\n' || r == ';' || r == '|' || r == '&':
			if r == '&' && i+1 < len(rs) && rs[i+1] == '>' {
				// &> / &>> target: only /dev/null
				flushWord()
				j := i + 2
				if j < len(rs) && rs[j] == '>' {
					j++
				}
				target, next := redirTarget(rs, j)
				if target != "/dev/null" {
					return nil, false
				}
				i = next - 1
				continue
			}
			endSeg()
		case r == '>' || r == '<':
			// An all-digit pending word is the redirect's fd ("2>"); any other
			// pending word ends before the operator.
			if inWord && !allDigits(cur.String()) {
				flushWord()
			} else {
				cur.Reset()
				inWord = false
			}
			if r == '<' {
				if i+1 < len(rs) && (rs[i+1] == '<' || rs[i+1] == '>' || rs[i+1] == '&') {
					return nil, false // here-doc, read-write open, fd games
				}
				target, next := redirTarget(rs, i+1)
				if target == "" {
					return nil, false
				}
				i = next - 1 // reading a file is fine; the word is consumed
				continue
			}
			j := i + 1
			if j < len(rs) && (rs[j] == '>' || rs[j] == '|') {
				j++
			}
			if j < len(rs) && rs[j] == '&' {
				// >&N: duplicate an fd — only a bare digit, then a word break.
				k := j + 1
				if k >= len(rs) || rs[k] < '0' || rs[k] > '9' || (k+1 < len(rs) && !strings.ContainsRune(" \t\n;|&", rs[k+1])) {
					return nil, false
				}
				i = k
				continue
			}
			target, next := redirTarget(rs, j)
			if target != "/dev/null" {
				return nil, false
			}
			i = next - 1
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	endSeg()
	return segs, true
}

// redirTarget reads the (unquoted) word after a redirection operator at
// rs[i:], returning it and the index just past it.
func redirTarget(rs []rune, i int) (string, int) {
	for i < len(rs) && (rs[i] == ' ' || rs[i] == '\t') {
		i++
	}
	var b strings.Builder
	for i < len(rs) && !strings.ContainsRune(" \t\n;|&<>", rs[i]) {
		if rs[i] == '\'' || rs[i] == '"' {
			return "", i
		}
		b.WriteRune(rs[i])
		i++
	}
	return b.String(), i
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// safeEnv are the only VAR=value prefixes a read-only command may carry:
// anything else can redirect what the command executes (GIT_EXTERNAL_DIFF,
// GOFLAGS, PATH, LD_PRELOAD, …).
var safeEnv = map[string]bool{"LC_ALL": true, "LANG": true, "LC_CTYPE": true, "TZ": true, "NO_COLOR": true, "TERM": true}

// readOnlyBins are commands that only inspect (with the per-command argument
// checks in readOnlySegment).
var readOnlyBins = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true, "wc": true, "grep": true, "egrep": true, "fgrep": true,
	"rg": true, "pwd": true, "echo": true, "printf": true, "which": true, "type": true, "file": true, "stat": true,
	"du": true, "df": true, "tree": true, "sort": true, "uniq": true, "cut": true, "tr": true, "diff": true,
	"cmp": true, "nl": true, "true": true, "false": true, "test": true, "[": true, "date": true, "uname": true,
	"whoami": true, "id": true, "hostname": true, "basename": true, "dirname": true, "realpath": true,
	"readlink": true, "jq": true, "cd": true, "sleep": true, "column": true, "md5sum": true, "sha256sum": true,
	"shasum": true, "sed": true, "find": true, "git": true, "go": true, "gofmt": true, "cargo": true,
}

var (
	sedPrint = regexp.MustCompile(`^(([0-9]+|\$)(,([0-9]+|\$))?)?p$`)
	sedSubst = regexp.MustCompile(`^s/[^/]*/[^/]*/[gIi0-9]*$`)
)

// goTestFlags are the go test / go vet flags allowed unasked (by name, any
// value). Everything else — -exec, -toolexec, -vettool, -mod, -o, -c,
// -overlay, profiles — asks.
var goTestFlags = map[string]bool{
	"run": true, "v": true, "count": true, "short": true, "race": true, "timeout": true, "cover": true,
	"covermode": true, "coverpkg": true, "json": true, "bench": true, "benchmem": true, "benchtime": true,
	"failfast": true, "shuffle": true, "tags": true, "cpu": true, "list": true, "skip": true, "p": true,
}

func readOnlySegment(words []string) bool {
	for len(words) > 0 && strings.Contains(words[0], "=") {
		if name, _, _ := strings.Cut(words[0], "="); !safeEnv[name] {
			return false
		}
		words = words[1:]
	}
	if len(words) == 0 {
		return false
	}
	bin, args := words[0], words[1:]
	if strings.Contains(bin, "/") || !readOnlyBins[bin] {
		return false // ./scripts/ls is not ls
	}
	// flag reports whether any argument is one of names (exact, or name=…),
	// with Go-style --x read as -x.
	flag := func(names ...string) bool {
		for _, a := range args {
			if strings.HasPrefix(a, "--") && (bin == "go" || bin == "gofmt") {
				a = a[1:]
			}
			n, _, _ := strings.Cut(a, "=")
			for _, want := range names {
				if n == want {
					return true
				}
			}
		}
		return false
	}
	// cluster reports whether a single-dash flag cluster contains any of chars.
	cluster := func(chars string) bool {
		for _, a := range args {
			if len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsAny(a[1:], chars) {
				return true
			}
		}
		return false
	}
	longFlag := func() bool {
		for _, a := range args {
			if strings.HasPrefix(a, "--") {
				return true
			}
		}
		return false
	}
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	switch bin {
	case "sed":
		// Only printing a range or a plain substitution to stdout; no -i
		// (in any spelling), no script files, no w/e commands.
		scripts := 0
		for i := 0; i < len(args); i++ {
			a := args[i]
			switch {
			case a == "-n" || a == "-E" || a == "-r":
			case a == "-e" && i+1 < len(args):
				i++
				if !sedPrint.MatchString(args[i]) && !sedSubst.MatchString(args[i]) {
					return false
				}
				scripts++
			case strings.HasPrefix(a, "-"):
				return false
			case scripts == 0:
				if !sedPrint.MatchString(a) && !sedSubst.MatchString(a) {
					return false
				}
				scripts++
			}
		}
		return scripts > 0
	case "find":
		for _, a := range args {
			if strings.HasPrefix(a, "-") && !findReadOnly[a] {
				return false
			}
		}
		return true
	case "sort":
		return !longFlag() && !cluster("oT")
	case "tree":
		return !longFlag() && !cluster("oRH")
	case "file":
		return !longFlag() && !cluster("C")
	case "rg":
		return !flag("--pre", "--pre-glob", "--search-zip", "-z")
	case "printf":
		return !flag("-v")
	case "date":
		for _, a := range args {
			if !strings.HasPrefix(a, "+") && a != "-u" && a != "-R" && a != "-I" {
				return false
			}
		}
		return true
	case "hostname":
		return len(args) == 0
	case "uniq":
		files := 0
		for i := 0; i < len(args); i++ {
			if args[i] == "-f" || args[i] == "-s" {
				i++
				continue
			}
			if !strings.HasPrefix(args[i], "-") {
				files++
			}
		}
		return files < 2 // `uniq in out` writes out
	case "gofmt":
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				switch strings.TrimLeft(a, "-") {
				case "l", "d", "s", "e":
				default:
					return false // -w and everything else asks
				}
			}
		}
		return true
	case "git":
		if flag("-O", "--open-files-in-pager", "--output", "--ext-diff", "--textconv", "--exec", "--upload-pack") {
			return false
		}
		for _, a := range args {
			if strings.HasPrefix(a, "-O") || strings.HasPrefix(a, "--open-files") {
				return false
			}
		}
		switch sub {
		case "status", "diff", "log", "show", "blame", "ls-files", "rev-parse", "describe", "grep", "shortlog", "rev-list", "cat-file":
			return true
		case "branch":
			return len(args) == 1 || (len(args) == 2 && (args[1] == "-a" || args[1] == "-v" || args[1] == "-vv" || args[1] == "--list"))
		case "remote":
			return len(args) == 1 || (len(args) == 2 && args[1] == "-v")
		case "stash":
			return len(args) == 2 && args[1] == "list"
		}
		return false
	case "go":
		rest := args
		if len(rest) > 0 {
			rest = rest[1:]
		}
		goFlagsOK := func(allowed map[string]bool) bool {
			for _, a := range rest {
				if !strings.HasPrefix(a, "-") {
					continue
				}
				n, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
				if !allowed[n] {
					return false
				}
			}
			return true
		}
		switch sub {
		case "test":
			return goFlagsOK(goTestFlags)
		case "vet":
			return goFlagsOK(map[string]bool{"json": true, "tags": true})
		case "build":
			// Packages compiled and discarded: several packages via ./... and
			// no output flag. A single main package would write a binary.
			hasAll := false
			for _, a := range rest {
				if strings.HasSuffix(a, "/...") || a == "./..." {
					hasAll = true
				}
			}
			return hasAll && goFlagsOK(map[string]bool{"v": true, "race": true, "tags": true})
		case "list":
			return goFlagsOK(map[string]bool{"m": true, "json": true, "f": true, "deps": true, "test": true, "e": true, "find": true})
		case "version", "doc":
			return goFlagsOK(map[string]bool{"m": true, "all": true, "short": true, "u": true, "src": true})
		case "env":
			return goFlagsOK(map[string]bool{"json": true})
		}
		return false
	case "cargo":
		if flag("--config", "-Z") || cluster("Z") {
			return false
		}
		return sub == "check" || sub == "test"
	}
	return true
}

// findReadOnly are the find primaries and options that only select or print
// to stdout (no -delete, -exec*, -ok*, -fprint*, -fls).
var findReadOnly = map[string]bool{
	"-name": true, "-iname": true, "-path": true, "-ipath": true, "-type": true, "-maxdepth": true,
	"-mindepth": true, "-size": true, "-mtime": true, "-mmin": true, "-newer": true, "-print": true,
	"-print0": true, "-not": true, "-o": true, "-or": true, "-a": true, "-and": true, "-prune": true,
	"-empty": true, "-regex": true, "-iregex": true, "-perm": true, "-user": true, "-group": true,
	"-follow": true, "-L": true, "-H": true, "-P": true, "-depth": true, "-xdev": true, "-ls": true,
	"-wholename": true, "-iwholename": true, "-links": true, "-lname": true, "-ilname": true,
}
