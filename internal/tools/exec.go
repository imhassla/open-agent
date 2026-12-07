package tools

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// maxBashBytes caps captured command output so a runaway command can't flood the
// context window or exhaust memory.
const maxBashBytes = 64 << 10

// Sandbox runs a shell command. The default runs on the host; a Docker sandbox
// can isolate network and cap resources for untrusted generated code. RunInDir
// runs in a specific working directory (empty dir == process cwd); Run is the
// cwd-relative convenience.
type Sandbox interface {
	Run(ctx context.Context, command string, timeoutSec int) (string, error)
	RunInDir(ctx context.Context, dir, command string, timeoutSec int) (string, error)
}

// active is the process-wide sandbox, set once at startup before workers run.
var active Sandbox = HostSandbox{}

// SetSandbox swaps the active sandbox.
func SetSandbox(s Sandbox) {
	if s != nil {
		switch docker := s.(type) {
		case DockerSandbox:
			if docker.mounts == nil {
				docker.mounts = &skillMounts{bundles: make(map[string]string)}
			}
			s = docker
		case *DockerSandbox:
			if docker.mounts == nil {
				docker.mounts = &skillMounts{bundles: make(map[string]string)}
			}
		}
		active = s
	}
}

// BashExec runs a command through the active sandbox. A non-zero exit is reported
// in the returned text (not as a Go error) so the agent can read and react to it.
func BashExec(ctx context.Context, command string, timeoutSec int) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", fmt.Errorf("empty command")
	}
	if err := CheckBashCommand(command); err != nil {
		return "", err
	}
	return active.Run(ctx, command, timeoutSec)
}

// BashExecDir is BashExec with an explicit working directory (used by the
// FAIL_TO_PASS baseline gate, which runs against a throwaway HEAD checkout).
func BashExecDir(ctx context.Context, dir, command string, timeoutSec int) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", fmt.Errorf("empty command")
	}
	// Same denylist as BashExec: metamorphic/tamper commands here can be
	// model-authored, and the deny rules are cwd-independent (/, ~, $HOME).
	if err := CheckBashCommand(command); err != nil {
		return "", err
	}
	return active.RunInDir(ctx, dir, command, timeoutSec)
}

// StreamRunner is the optional capability of a sandbox that can tee output to a
// live writer as it runs (not just return it on completion). The host sandbox
// implements it; a sandbox that can't stream simply isn't asserted to it and
// callers fall back to the buffered BashExec.
type StreamRunner interface {
	RunStream(ctx context.Context, command string, timeoutSec int, w io.Writer) (string, error)
}

// BashExecStream runs a command and, when the active sandbox supports streaming,
// tees combined stdout/stderr to w live while still returning the captured
// (capped) result. When the active sandbox can't stream (e.g. Docker), it falls
// back to the buffered BashExec — same result, just no live output.
func BashExecStream(ctx context.Context, command string, timeoutSec int, w io.Writer) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", fmt.Errorf("empty command")
	}
	if err := CheckBashCommand(command); err != nil {
		return "", err
	}
	if sr, ok := active.(StreamRunner); ok && w != nil {
		return sr.RunStream(ctx, command, timeoutSec, w)
	}
	return active.Run(ctx, command, timeoutSec)
}

// RunStream implements StreamRunner for the host sandbox.
func (HostSandbox) RunStream(ctx context.Context, command string, timeoutSec int, w io.Writer) (string, error) {
	return execCaptureStream(ctx, timeoutSec, "", w, "bash", "-c", command)
}

// HostSandbox runs commands directly on the host (default).
type HostSandbox struct{}

func (h HostSandbox) Run(ctx context.Context, command string, timeoutSec int) (string, error) {
	return h.RunInDir(ctx, "", command, timeoutSec)
}

func (HostSandbox) RunInDir(ctx context.Context, dir, command string, timeoutSec int) (string, error) {
	return execCapture(ctx, timeoutSec, dir, "bash", "-c", command)
}

// DockerSandbox runs commands in a throwaway container with no network and
// resource caps, bind-mounting the working directory read-write so file edits
// persist. Requires docker on PATH (verify with DockerAvailable).
type DockerSandbox struct {
	Image  string // default alpine:3.20
	CPUs   string // default "2"
	Memory string // default "2g"
	mounts *skillMounts
}

func (d DockerSandbox) Run(ctx context.Context, command string, timeoutSec int) (string, error) {
	return d.RunInDir(ctx, "", command, timeoutSec)
}

func (d DockerSandbox) RunInDir(ctx context.Context, dir, command string, timeoutSec int) (string, error) {
	mountDir := dir
	if mountDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		mountDir = wd
	}
	var err error
	mountDir, err = filepath.Abs(mountDir)
	if err != nil {
		return "", err
	}
	mountDir, err = filepath.EvalSymlinks(mountDir)
	if err != nil {
		return "", err
	}
	image := d.Image
	if image == "" {
		image = "alpine:3.20"
	}
	cpus := d.CPUs
	if cpus == "" {
		cpus = "2"
	}
	mem := d.Memory
	if mem == "" {
		mem = "2g"
	}
	args := []string{"run", "--rm", "--network", "none", "--cpus", cpus, "--memory", mem}
	args = append(args, d.skillMountArgs(mountDir)...)
	args = append(args, "-w", "/work", image, "sh", "-lc", command)
	return execCapture(ctx, timeoutSec, "", "docker", args...)
}

// DockerAvailable reports whether the docker CLI is on PATH.
func DockerAvailable() bool {
	_, err := exec.LookPath("docker")
	return err == nil
}

// groupCmd builds a command that runs in its OWN process group so a timeout can
// kill the whole tree — background jobs (`&`), pipelines and subshells — not just
// the top-level shell. Without this a leaked child keeps the output pipe open and
// the wait blocks long past the deadline (the "hangs after timeout_sec" bug).
//
// Not a new session (Setsid): the command keeps the controlling terminal, so
// sudo finds the credentials the user cached in it (`sudo -v` before a Kali
// session) — without a terminal every sudo would need NOPASSWD.
func groupCmd(cctx context.Context, dir, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(cctx, name, args...)
	cmd.Dir = dir // empty => inherit the process working directory
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		// Negative PID signals the whole process group led by the child.
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
			return err
		}
		return os.ErrProcessDone
	}
	// Backstop: if a grandchild still holds the pipe after the group kill, don't
	// wait on it forever — abandon the I/O copy shortly after cancellation.
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// finalizeResult applies the shared result formatting (cap, timeout/exit
// wrapping, empty-output marker) so the buffered and streaming paths agree.
func finalizeResult(raw string, timedOut bool, timeoutSec int, runErr error) (string, error) {
	res := capOutput(strings.TrimSpace(raw))
	if timedOut {
		return res, fmt.Errorf("command timed out after %ds", timeoutSec)
	}
	if runErr != nil {
		return fmt.Sprintf("exit error: %v\n--- output ---\n%s", runErr, res), nil
	}
	if res == "" {
		res = "(command produced no output)"
	}
	return res, nil
}

func execCapture(ctx context.Context, timeoutSec int, dir, name string, args ...string) (string, error) {
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	cctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	cmd := groupCmd(cctx, dir, name, args...)
	var capture boundedCapture
	cmd.Stdout = &capture
	cmd.Stderr = &capture
	err := cmd.Run()
	return finalizeResult(capture.String(), cctx.Err() == context.DeadlineExceeded, timeoutSec, err)
}

// execCaptureStream is execCapture that ALSO tees combined stdout/stderr to w as
// it runs, so the caller sees live progress. Capture remains bounded regardless
// of how much output the command produces.
func execCaptureStream(ctx context.Context, timeoutSec int, dir string, w io.Writer, name string, args ...string) (string, error) {
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	cctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	cmd := groupCmd(cctx, dir, name, args...)
	var capture boundedCapture
	mw := io.MultiWriter(&capture, w) // bounded capture + live output
	cmd.Stdout = mw
	cmd.Stderr = mw

	runErr := cmd.Run()
	return finalizeResult(capture.String(), cctx.Err() == context.DeadlineExceeded, timeoutSec, runErr)
}

// boundedCapture retains only enough bytes to produce capOutput's head/tail
// representation while always reporting the full write as consumed.
type boundedCapture struct {
	mu    sync.Mutex
	head  []byte
	tail  []byte
	total int
}

func (c *boundedCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	c.total += n
	half := maxBashBytes / 2
	if len(c.head) < half {
		take := half - len(c.head)
		if take > len(p) {
			take = len(p)
		}
		c.head = append(c.head, p[:take]...)
		p = p[take:]
	}
	if len(p) >= half {
		c.tail = append(c.tail[:0], p[len(p)-half:]...)
	} else if len(p) > 0 {
		if overflow := len(c.tail) + len(p) - half; overflow > 0 {
			copy(c.tail, c.tail[overflow:])
			c.tail = c.tail[:len(c.tail)-overflow]
		}
		c.tail = append(c.tail, p...)
	}
	return n, nil
}

func (c *boundedCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.total <= maxBashBytes {
		return string(append(append([]byte(nil), c.head...), c.tail...))
	}
	// Shrink head and tail so head+marker+tail stays within maxBashBytes:
	// finalizeResult runs capOutput again, and an over-limit string would be
	// re-capped through the middle — dropping this marker and reporting a bogus
	// "[~30 bytes capped]" instead of the real count.
	keep := maxBashBytes/2 - capReserve
	head, tail := c.head[:min(keep, len(c.head))], c.tail[len(c.tail)-min(keep, len(c.tail)):]
	return fmt.Sprintf("%s\n…[%d bytes capped%s]…\n%s", head, c.total-len(head)-len(tail), capHint, tail)
}

// capOutput keeps the head and tail of oversized output with a marker between.
func capOutput(s string) string {
	if len(s) <= maxBashBytes {
		return s
	}
	half := maxBashBytes / 2
	return fmt.Sprintf("%s\n…[%d bytes capped%s]…\n%s", s[:half], len(s)-maxBashBytes, capHint, s[len(s)-half:])
}

// capHint follows the capped count in the marker: models cat a whole large
// source file, see its head and tail, and edit the middle from guesses.
const capHint = " — the middle is NOT shown; for a source file grep -n the spot and read_file start/end, for long output redirect it to a file and grep/tail that"

// capReserve is what head+tail give up so the marker fits in maxBashBytes.
const capReserve = 128
