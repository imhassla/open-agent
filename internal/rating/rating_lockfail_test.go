//go:build unix

package rating

import (
	"os"
	"path/filepath"
	"testing"
)

// TestUpdateManySkipsSaveWhenLockFails pins the cross-process safety guarantee:
// when the advisory lock cannot be acquired, UpdateMany must NOT fold into and
// save its possibly stale in-memory map, because that whole-state write would
// overwrite updates another process made after we loaded. The batch is dropped
// instead (the same trade-off SeedIfAbsent makes).
func TestUpdateManySkipsSaveWhenLockFails(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ratings.json")
	if err := os.WriteFile(p, []byte(`{"code|mine":{"samples":1,"pass_rate":1,"avg_cost":0.1}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s := Open(p) // in-memory snapshot: code|mine, 1 sample

	// Another process updates the file after we loaded it.
	other := []byte(`{"code|other":{"samples":9,"pass_rate":0.9,"avg_cost":0.02}}`)
	if err := os.WriteFile(p, other, 0o644); err != nil {
		t.Fatal(err)
	}

	// Make lock acquisition fail: the lock path is a directory, so opening it
	// read-write fails (EISDIR) on unix.
	if err := os.Mkdir(p+".lock", 0o755); err != nil {
		t.Fatal(err)
	}
	if fl, err := lockRatings(p); err == nil {
		fl.unlock()
		t.Fatal("test premise broken: lockRatings unexpectedly succeeded")
	}

	s.UpdateMany([]Observation{{Bucket: "code", Model: "mine", Passed: true, CostUSD: 0.1}})

	// The other process's update must survive untouched.
	got, ok := Open(p).Get("code", "other")
	if !ok || got.Samples != 9 {
		t.Fatalf("concurrent update clobbered: %+v ok=%v, want 9 samples", got, ok)
	}
	if _, ok := Open(p).Get("code", "mine"); ok {
		t.Error("stale in-memory map was persisted despite lock failure")
	}
	// The dropped batch must not have been folded into memory either.
	if st, ok := s.Get("code", "mine"); !ok || st.Samples != 1 {
		t.Errorf("in-memory fold happened despite lock failure: %+v ok=%v, want 1 sample", st, ok)
	}
}
