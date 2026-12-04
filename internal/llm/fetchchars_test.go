package llm

import "testing"

func TestFetchCharsFollowsTheWindow(t *testing.T) {
	pricingMu.Lock()
	old := contextLengths
	contextLengths = map[string]int{"small": 16000, "mid": 131072, "huge": 1048576}
	pricingMu.Unlock()
	defer func() { pricingMu.Lock(); contextLengths = old; pricingMu.Unlock() }()

	for slug, want := range map[string]int{"small": fetchCharsMin, "mid": 28672, "huge": fetchCharsMax, "unknown": FetchCharsDefault} {
		if got := FetchChars(slug); got != want {
			t.Errorf("FetchChars(%s) = %d, want %d", slug, got, want)
		}
	}
}
