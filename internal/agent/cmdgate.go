package agent

import (
	"context"
	"io"
	"path/filepath"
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
	t, ok := reg.Get("bash")
	if !ok {
		return
	}
	allowed := func(a map[string]any) bool {
		cmd := argStr(a, "command")
		if ReadOnlyCommand(cmd) {
			return true
		}
		approvalMu.Lock()
		defer approvalMu.Unlock()
		return approve(cmd)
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

const commandRejectMsg = "The user REJECTED this command; it was NOT run. Do not retry the same command — " +
	"revise your approach (a read-only check, or an edit through edit_file) or ask the user what they would prefer."

// safeRedirect matches output redirections that cannot write a file.
var safeRedirect = regexp.MustCompile(`(\d?>&\d|&?\d?>\s*/dev/null)`)

var segmentSep = regexp.MustCompile(`&&|\|\||[;|\n&]`)

// envAssign is a leading VAR=value word.
var envAssign = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=\S*$`)

// readOnlyBins are commands that only inspect (with the per-command argument
// checks in readOnlySegment).
var readOnlyBins = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true, "wc": true, "grep": true, "egrep": true, "fgrep": true,
	"rg": true, "pwd": true, "echo": true, "printf": true, "which": true, "type": true, "file": true, "stat": true,
	"du": true, "df": true, "tree": true, "sort": true, "uniq": true, "cut": true, "tr": true, "diff": true,
	"cmp": true, "nl": true, "true": true, "false": true, "test": true, "[": true, "date": true, "uname": true,
	"whoami": true, "id": true, "hostname": true, "basename": true, "dirname": true, "realpath": true,
	"readlink": true, "jq": true, "cd": true, "sleep": true, "column": true, "md5sum": true, "sha256sum": true,
	"shasum": true, "env": true, "sed": true, "find": true, "git": true, "go": true, "gofmt": true, "cargo": true,
}

// ReadOnlyCommand reports whether a shell command plainly only reads: every
// segment (split on && || ; | and newlines) is a known inspection command with
// safe arguments, and nothing redirects output into a file. Unsure → false
// (the caller asks): a false "read-only" would run a write unasked, a false
// "writes" only costs one prompt.
func ReadOnlyCommand(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || strings.ContainsAny(cmd, "`") || strings.Contains(cmd, "$(") || strings.Contains(cmd, "<(") {
		return false
	}
	cmd = safeRedirect.ReplaceAllString(cmd, " ")
	if strings.Contains(cmd, ">") {
		return false
	}
	for _, seg := range segmentSep.Split(cmd, -1) {
		if seg = strings.TrimSpace(seg); seg != "" && !readOnlySegment(seg) {
			return false
		}
	}
	return true
}

func readOnlySegment(seg string) bool {
	words := strings.Fields(seg)
	for len(words) > 0 && envAssign.MatchString(words[0]) {
		words = words[1:]
	}
	if len(words) == 0 {
		return false
	}
	bin, args := filepath.Base(words[0]), words[1:]
	if !readOnlyBins[bin] {
		return false
	}
	has := func(prefixes ...string) bool {
		for _, a := range args {
			for _, p := range prefixes {
				if a == p || strings.HasPrefix(a, p) {
					return true
				}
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
		return !has("-i", "--in-place")
	case "sort", "tree":
		return !has("-o", "--output")
	case "uniq":
		files := 0
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				files++
			}
		}
		return files < 2 // `uniq in out` writes out
	case "find":
		return !has("-delete", "-exec", "-execdir", "-ok", "-fprint", "-fls")
	case "env":
		return len(args) == 0 // `env cmd` runs cmd
	case "gofmt":
		return !has("-w")
	case "git":
		switch sub {
		case "status", "diff", "log", "show", "blame", "ls-files", "rev-parse", "describe", "grep", "shortlog":
			return !has("--output")
		case "branch":
			return len(args) == 1 || (len(args) == 2 && (args[1] == "-a" || args[1] == "-v" || args[1] == "--list"))
		}
		return false
	case "go":
		switch sub {
		case "test":
			return !has("-c", "-o", "-coverprofile", "-cpuprofile", "-memprofile", "-blockprofile", "-mutexprofile", "-trace")
		case "vet", "list", "version", "env", "doc":
			return !(sub == "env" && has("-w"))
		case "build":
			// `go build` in a main package writes a binary; ./... or -o /dev/null don't.
			return has("./...") || strings.Contains(seg, "-o /dev/null")
		}
		return false
	case "cargo":
		return sub == "check" || sub == "test"
	}
	return true
}
