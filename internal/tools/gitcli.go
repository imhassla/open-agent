package tools

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The git tools shell out to the `git` CLI rather than linking a pure-Go
// implementation: it keeps the binary small (no go-git / crypto deps — this
// matters on a Raspberry Pi) and the CLI honors every ignore source
// (.gitignore, info/exclude, core.excludesFile, the XDG default) natively.

// gitRepoEnv are the variables that would redirect `git -C <root>` to a
// different repository than the one at root (e.g. when open-agent itself runs
// inside a git hook); they are dropped so root alone selects the repo.
var gitRepoEnv = []string{
	"GIT_DIR=", "GIT_WORK_TREE=", "GIT_INDEX_FILE=", "GIT_OBJECT_DIRECTORY=",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES=", "GIT_COMMON_DIR=", "GIT_NAMESPACE=",
}

func gitEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		drop := false
		for _, p := range gitRepoEnv {
			if strings.HasPrefix(kv, p) {
				drop = true
				break
			}
		}
		if !drop {
			env = append(env, kv)
		}
	}
	env = append(env, "LC_ALL=C", "GIT_TERMINAL_PROMPT=0")
	return append(env, extra...)
}

// gitCommand builds `git -C root <args>` with a neutral environment.
// core.fsmonitor is forced off so a repo's config can't make a read-only query
// execute a hook program.
func gitCommand(ctx context.Context, root string, args ...string) *exec.Cmd {
	full := append([]string{"-C", root, "-c", "core.fsmonitor=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = gitEnv()
	return cmd
}

// gitRun runs `git -C root <args>` and returns its stdout; a non-zero exit
// becomes an error carrying git's stderr.
func gitRun(ctx context.Context, root string, args ...string) (string, error) {
	cmd := gitCommand(ctx, root, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", gitSubcommand(args), msg)
	}
	return stdout.String(), nil
}

// gitSubcommand names the subcommand in args (for error messages), skipping
// global options.
func gitSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "-c":
			i++
		case !strings.HasPrefix(args[i], "-"):
			return args[i]
		}
	}
	return strings.Join(args, " ")
}

// repoTop resolves the top-level directory of the worktree containing root
// (searching parents like git does). The result is root's absolute path joined
// with git's relative cdup, so symlinked spellings of root are preserved.
func repoTop(root string) (string, error) {
	if root == "" {
		root = "."
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	out, err := gitRun(context.Background(), abs, "rev-parse", "--show-cdup")
	if err != nil {
		return "", err
	}
	return filepath.Clean(filepath.Join(abs, strings.TrimRight(out, "\n"))), nil
}

// Per-path status codes, as printed by `git status --porcelain`.
const (
	gitUnmodified byte = ' '
	gitModified   byte = 'M'
	gitAdded      byte = 'A'
	gitDeleted    byte = 'D'
	gitRenamed    byte = 'R'
	gitCopied     byte = 'C'
	gitUntracked  byte = '?'
)

// fileStatus is one path's index (Staging) and worktree status code.
type fileStatus struct{ Staging, Worktree byte }

func (s fileStatus) unmodified() bool {
	return s.Staging == gitUnmodified && s.Worktree == gitUnmodified
}

// gitStatus maps repo-relative slash paths to their status.
type gitStatus map[string]fileStatus

// IsClean reports whether no path has any staged or worktree change.
func (st gitStatus) IsClean() bool {
	for _, s := range st {
		if !s.unmodified() {
			return false
		}
	}
	return true
}

// repoStatus returns the status of the worktree at top (paths relative to the
// repo root, every untracked file listed individually, ignored files omitted).
// Renames are reported as a delete plus an add, and --no-optional-locks keeps
// the query from rewriting the live index.
func repoStatus(ctx context.Context, top string) (gitStatus, error) {
	out, err := gitRun(ctx, top, "--no-optional-locks", "status", "--porcelain=v1", "-z",
		"--untracked-files=all", "--no-renames")
	if err != nil {
		return nil, err
	}
	return parsePorcelainZ(out), nil
}

// parsePorcelainZ parses `git status --porcelain=v1 -z`: "XY path" fields
// separated by NUL, where a rename/copy entry is followed by an extra field
// holding the original path. The original path is recorded as deleted (for a
// rename) so callers that reflect deletions still see it. A type change (T) is
// reported as a modification.
func parsePorcelainZ(out string) gitStatus {
	st := gitStatus{}
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if len(f) < 4 || f[2] != ' ' {
			continue
		}
		x, y, p := normStatus(f[0]), normStatus(f[1]), f[3:]
		st[p] = fileStatus{Staging: x, Worktree: y}
		if x == gitRenamed || x == gitCopied || y == gitRenamed || y == gitCopied {
			i++
			if i < len(fields) && fields[i] != "" && (x == gitRenamed || y == gitRenamed) {
				if _, seen := st[fields[i]]; !seen {
					orig := fileStatus{Staging: gitUnmodified, Worktree: gitUnmodified}
					if x == gitRenamed {
						orig.Staging = gitDeleted
					}
					if y == gitRenamed {
						orig.Worktree = gitDeleted
					}
					st[fields[i]] = orig
				}
			}
		}
	}
	return st
}

func normStatus(c byte) byte {
	if c == 'T' {
		return gitModified
	}
	return c
}

// headHasTree reports whether root's repository has a HEAD commit.
func headHasTree(ctx context.Context, top string) bool {
	_, err := gitRun(ctx, top, "rev-parse", "--verify", "--quiet", "HEAD^{tree}")
	return err == nil
}

// headBlob returns the raw committed contents of path (repo-relative, slash
// separated) at HEAD; ok=false when HEAD doesn't track it.
func headBlob(ctx context.Context, top, path string) (string, bool) {
	out, err := gitRun(ctx, top, "cat-file", "blob", "HEAD:"+path)
	if err != nil {
		return "", false
	}
	return out, true
}

// materializeHEAD writes every blob of HEAD's tree into dest as raw committed
// bytes (no smudge/eol filters), preserving the executable bit and reproducing
// symlinks as symlinks — so the baseline checkout is structurally faithful to
// HEAD. Submodule entries are skipped. It never touches the live tree or index.
func materializeHEAD(ctx context.Context, top, dest string) error {
	ls, err := gitRun(ctx, top, "ls-tree", "-r", "-z", "--full-tree", "HEAD")
	if err != nil {
		return err
	}
	type entry struct{ mode, oid, path string }
	var entries []entry
	for _, rec := range strings.Split(ls, "\x00") {
		// "<mode> SP <type> SP <oid> TAB <path>"
		tab := strings.IndexByte(rec, '\t')
		if tab < 0 {
			continue
		}
		meta := strings.Fields(rec[:tab])
		if len(meta) != 3 || meta[1] != "blob" {
			continue
		}
		entries = append(entries, entry{meta[0], meta[2], rec[tab+1:]})
	}
	if len(entries) == 0 {
		return nil
	}

	cmd := gitCommand(ctx, top, "cat-file", "--batch")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		w := bufio.NewWriter(stdin)
		for _, e := range entries {
			fmt.Fprintln(w, e.oid)
		}
		_ = w.Flush()
		_ = stdin.Close()
	}()
	r := bufio.NewReaderSize(stdout, 64<<10)
	werr := func() error {
		for _, e := range entries {
			// "<oid> SP <type> SP <size> LF <contents> LF"
			hdr, err := r.ReadString('\n')
			if err != nil {
				return err
			}
			parts := strings.Fields(hdr)
			if len(parts) != 3 {
				return fmt.Errorf("git cat-file: unexpected header %q", strings.TrimSpace(hdr))
			}
			size, err := strconv.ParseInt(parts[2], 10, 64)
			if err != nil {
				return err
			}
			abs := filepath.Join(dest, filepath.FromSlash(e.path))
			if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
				return err
			}
			if e.mode == "120000" {
				target := make([]byte, size)
				if _, err := io.ReadFull(r, target); err != nil {
					return err
				}
				_ = os.Remove(abs)
				if err := os.Symlink(string(target), abs); err != nil { // blob contents == link target
					return err
				}
			} else {
				mode := os.FileMode(0o644)
				if e.mode == "100755" {
					mode = 0o755
				}
				f, err := os.OpenFile(abs, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
				if err != nil {
					return err
				}
				_, cerr := io.CopyN(f, r, size)
				if err := f.Close(); cerr == nil {
					cerr = err
				}
				if cerr != nil {
					return cerr
				}
			}
			if _, err := r.Discard(1); err != nil { // trailing LF
				return err
			}
		}
		return nil
	}()
	if werr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return werr
	}
	return cmd.Wait()
}

// GitCommitFiles records paths (all changes when none are given) as a new
// commit in the repository at dir, initializing it first if needed. The
// author/committer identity and date are fixed by the arguments, and the
// user's hooks and signing config are bypassed — for seeding deterministic
// fixture repos (bench, tests).
func GitCommitFiles(dir, msg, name, email string, when time.Time, paths ...string) error {
	ctx := context.Background()
	if _, err := gitRun(ctx, dir, "init", "-q"); err != nil {
		return err
	}
	add := []string{"add", "-A"}
	if len(paths) > 0 {
		add = append([]string{"add", "--"}, paths...)
	}
	if _, err := gitRun(ctx, dir, add...); err != nil {
		return err
	}
	date := fmt.Sprintf("@%d %s", when.Unix(), when.Format("-0700"))
	cmd := gitCommand(ctx, dir, "-c", "user.name="+name, "-c", "user.email="+email,
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath="+os.DevNull,
		"commit", "-q", "--no-verify", "-m", msg)
	cmd.Env = gitEnv(
		"GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email, "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME="+name, "GIT_COMMITTER_EMAIL="+email, "GIT_COMMITTER_DATE="+date,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git commit: %s", strings.TrimSpace(string(out)))
	}
	return nil
}
