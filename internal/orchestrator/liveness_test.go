package orchestrator

import (
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/rating"
)

// liveExcept installs a catalog containing every slug any family routes to,
// minus the dead ones.
func liveExcept(t *testing.T, dead ...string) {
	t.Helper()
	isDead := map[string]bool{}
	for _, m := range dead {
		isDead[m] = true
	}
	var live []string
	for _, models := range familyModels {
		for _, m := range models {
			if !isDead[m] {
				live = append(live, m)
			}
		}
	}
	llm.SetLiveCatalog(live)
	t.Cleanup(func() { llm.SetLiveCatalog(nil) })
}

func TestRoutesForFallsBackToLiveSibling(t *testing.T) {
	liveExcept(t, llm.ModelCoder)
	r := RoutesFor(FamilyKimi)
	if r[RoleCode].Model == llm.ModelCoder || r[RoleCode].Model == "" {
		t.Fatalf("dead coder slug must be replaced by a live sibling, got %q", r[RoleCode].Model)
	}
	if !llm.ModelLive(r[RoleCode].Model) {
		t.Fatalf("fallback %q is not live", r[RoleCode].Model)
	}
	if r[RoleAsk].Model != llm.ModelFlagship {
		t.Errorf("live routes must be untouched, ask = %q", r[RoleAsk].Model)
	}
}

func TestRoutesForAllDeadKeepsStaticPick(t *testing.T) {
	llm.SetLiveCatalog([]string{"unrelated/model"})
	t.Cleanup(func() { llm.SetLiveCatalog(nil) })
	if got := RoutesFor(FamilyOpenAI)[RoleCode].Model; got != llm.OpenAILuna {
		t.Errorf("nothing live in the family: static pick must stand, got %q", got)
	}
}

func TestCandidatesSkipDeadModels(t *testing.T) {
	liveExcept(t, llm.TencentHy4, llm.QwenCoder)
	d := &Deps{Rating: rating.Open(""), Routing: true, Family: FamilyKimi}
	cands := d.candidateModelsForRole(RoleCode)
	qwenFallback := RoutesFor(FamilyQwen)[RoleCode].Model
	found := false
	for _, m := range cands {
		if m == llm.TencentHy4 || m == llm.QwenCoder {
			t.Errorf("dead rung %q left on the ladder", m)
		}
		if m == qwenFallback {
			found = true
		}
	}
	// The qwen family is still represented, through its live sibling.
	if !found {
		t.Errorf("qwen family should keep a live fallback rung %q, got %v", qwenFallback, cands)
	}
}

func TestNewFamiliesRegistered(t *testing.T) {
	for f, slug := range map[Family]string{FamilyTencent: llm.TencentHy4, FamilyXiaomi: llm.XiaomiMimo} {
		if !KnownFamily(f) {
			t.Errorf("%s not a known family", f)
		}
		for role, r := range RoutesFor(f) {
			if r.Model != slug {
				t.Errorf("%s/%s routes to %q, want %q", f, role, r.Model, slug)
			}
		}
		if !llm.KnownModel(slug) {
			t.Errorf("%s has no pricing", slug)
		}
	}
}
