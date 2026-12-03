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
	low := strings.ToLower(goal)
	for _, p := range changed {
		base := filepath.Base(p)
		if !reScratchFile.MatchString(base) || strings.Contains(low, strings.ToLower(base)) {
			continue
		}
		if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if exec.Command("git", "ls-files", "--error-unmatch", "--", p).Run() == nil {
			continue // tracked: never delete
		}
		if os.Remove(p) == nil {
			removed = append(removed, p)
		}
	}
	return removed
}
