package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// reScratchFile matches worker scratch artifacts: scratch-note-json-report.md,
// notes.scratch.txt, x.orig / x.rej leftovers of a failed patch.
//
// Only "scratch" names and patch leftovers: a tmp_/temp prefix is also how a
// task may legitimately name a real output, and deleting a deliverable is far
// worse than leaving a note behind.
var reScratchFile = regexp.MustCompile(`(?i)(^scratch[-_.]|[-_.]scratch([-_.]|$)|\.(orig|rej)$)`)

// removeScratchFiles deletes worker scratch files that THIS run created: the
// path must be among the run's changed paths, untracked in git (never a file the
// user committed), match reScratchFile, and not be named by the goal (a user who
// asks for "tmp_report.md" gets to keep it). Workers were observed leaving
// scratch-note-*.md behind after a read-only survey task was forced through the
// code gate. Returns the removed paths.
func removeScratchFiles(goal string, changed []string) []string {
	var removed []string
	var prefix string
	havePrefix := false
	low := strings.ToLower(goal)
	for _, p := range changed {
		base := filepath.Base(p)
		if !reScratchFile.MatchString(base) || strings.Contains(low, strings.ToLower(base)) {
			continue
		}
		// Git status paths are repo-relative even when invoked below the
		// root. Only clean up inside the current working directory.
		if !havePrefix {
			out, err := exec.Command("git", "rev-parse", "--show-prefix").Output()
			if err != nil {
				return removed
			}
			prefix = strings.TrimSuffix(string(out), "\n")
			havePrefix = true
		}
		local, ok := strings.CutPrefix(p, prefix)
		if !ok || !filepath.IsLocal(local) {
			continue
		}
		if fi, err := os.Lstat(local); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		// Require a positive, exact untracked match. A failed Git query
		// cannot establish that a file is safe to remove.
		out, err := exec.Command("git", "--literal-pathspecs", "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--", local).Output()
		if err != nil || string(out) != p+"\x00" {
			continue
		}
		if os.Remove(local) == nil {
			removed = append(removed, p)
		}
	}
	return removed
}
