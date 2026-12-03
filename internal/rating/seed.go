package rating

import (
	_ "embed"
	"encoding/json"
	"os"
	"path/filepath"
)

// seedRatings is a curated starter rating table shipped with the binary so a
// fresh install does not cold-start every task on the cheapest rung. It encodes
// modest learned pass-rates/costs per (role, class, model) from real runs; the
// ladder keeps adapting from it. Excludes single-sample noise and legacy roles.
//
//go:embed seed_ratings.json
var seedRatings []byte

// SeedIfAbsent writes the embedded starter ratings to path when no rating file
// exists there yet — giving new users a warm ladder on first run. Best-effort:
// any error (bad path, unwritable dir) is silently ignored, leaving the store to
// start empty exactly as before. Never overwrites an existing (user-learned) file.
//
// The absence check and the seed write happen under the SAME advisory file lock
// that UpdateMany takes, and the absence is re-checked after acquiring it. Without
// that, two processes starting for the first time could both observe "absent"; the
// slower one's delayed rename would then clobber ratings the faster one had already
// seeded and updated. Serializing means the loser sees the winner's file and backs
// off, and no update can interleave between the check and the write.
func SeedIfAbsent(path string) {
	if path == "" {
		return
	}
	if _, err := os.Stat(path); err == nil {
		return // fast path: no lock/dir side effects when ratings already exist
	}
	// Validate the embedded seed parses before writing it (guards a bad build).
	var probe map[string]*Stat
	if json.Unmarshal(seedRatings, &probe) != nil {
		return
	}
	// The lock lives beside the ratings file, so the directory must exist first.
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	fl, err := lockRatings(path)
	if err != nil {
		return // cannot serialize with updates — do not risk clobbering them
	}
	defer fl.unlock()
	// Re-check absence now that we hold the lock: another process may have seeded
	// (and updated) the file while we were waiting for it.
	if _, err := os.Stat(path); err == nil {
		return // user already has ratings — never clobber learned data
	}
	tmp := path + ".seed.tmp"
	if os.WriteFile(tmp, seedRatings, 0o644) == nil {
		_ = os.Rename(tmp, path)
	}
}

// OpenSeeded seeds the path from the embedded starter ratings if it is absent,
// then opens it — the production entrypoint so a fresh install starts warm.
func OpenSeeded(path string) *Store {
	SeedIfAbsent(path)
	return Open(path)
}
