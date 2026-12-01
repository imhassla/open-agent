package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestModelLiveUnknownWhenCatalogNotFetched(t *testing.T) {
	SetLiveCatalog(nil)
	if !ModelLive("any/thing") {
		t.Fatal("unfetched catalog must count every slug as live")
	}
	if err := CheckPinnedModel("--model", "any/thing"); err != nil {
		t.Fatalf("unfetched catalog must not block a pin: %v", err)
	}
}

func TestCheckPinnedModelDeadSlugFailsFast(t *testing.T) {
	SetLiveCatalog([]string{"a/live"})
	t.Cleanup(func() { SetLiveCatalog(nil) })
	if !ModelLive("a/live") || ModelLive("b/dead") {
		t.Fatal("liveness must follow the installed catalog")
	}
	if err := CheckPinnedModel("--plan-model", "a/live"); err != nil {
		t.Fatalf("live pin rejected: %v", err)
	}
	if err := CheckPinnedModel("", ""); err != nil {
		t.Fatalf("empty pin must pass: %v", err)
	}
	err := CheckPinnedModel("--plan-model", "b/dead")
	if err == nil || !strings.Contains(err.Error(), "--plan-model") || !strings.Contains(err.Error(), "b/dead") {
		t.Fatalf("want clear dead-slug error naming flag and slug, got %v", err)
	}
}

func TestRefreshPricingRecordsLiveSlugsSkippingExpired(t *testing.T) {
	yesterday := time.Now().AddDate(0, 0, -2).Format("2006-01-02")
	nextMonth := time.Now().AddDate(0, 1, 0).Format("2006-01-02")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"data":[
			{"id":"x/live","pricing":{"prompt":"0.000001","completion":"0.000002"}},
			{"id":"x/expired","expiration_date":"` + yesterday + `","pricing":{"prompt":"0.000001","completion":"0.000002"}},
			{"id":"x/expiring","expiration_date":"` + nextMonth + `","pricing":{"prompt":"0.000001","completion":"0.000002"}}]}`))
	}))
	defer srv.Close()
	t.Cleanup(func() { SetLiveCatalog(nil) })
	c := New("k")
	c.BaseURL = srv.URL + "/chat/completions"
	if err := RefreshPricing(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if !ModelLive("x/live") || !ModelLive("x/expiring") {
		t.Error("listed, unexpired slugs must be live")
	}
	if ModelLive("x/expired") || ModelLive("moonshotai/kimi-k2-thinking") {
		t.Error("expired or unlisted slugs must be dead")
	}
}
