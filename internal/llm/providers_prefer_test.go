package llm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeEndpointCache seeds the on-disk endpoint cache so routing tests run
// offline. Each entry is tag, provider_name, prompt price (cache read equal).
func writeEndpointCache(t *testing.T, model string, eps []endpointInfo) {
	t.Helper()
	t.Setenv("OPEN_AGENT_PROVIDER_MODE", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".open-agent", "cache", "endpoints")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"data": map[string]any{"endpoints": eps}})
	if err != nil {
		t.Fatal(err)
	}
	name := strings.ReplaceAll(model, "/", "__") + ".json"
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func pricedEndpoint(tag, provider, prompt string) endpointInfo {
	e := endpointInfo{Tag: tag, ProviderName: provider, Quant: "fp8"}
	e.Pricing.Prompt, e.Pricing.Completion, e.Pricing.CacheRead = prompt, "0", prompt
	e.Params = []string{"tools"}
	return e
}

func orderTags(rs []rankedEndpoint) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.tag)
	}
	return out
}

func TestProviderOrderPrefersPreviousWithinFivePercent(t *testing.T) {
	model := DeepSeekCoder
	writeEndpointCache(t, model, []endpointInfo{
		pricedEndpoint("a/fp8", "Alpha", "0.000001"),
		pricedEndpoint("b/fp8", "Beta", "0.00000103"),   // 3% over cheapest
		pricedEndpoint("c/fp8", "Gamma", "0.00000104"),  // 4% over cheapest
		pricedEndpoint("d/fp8", "Delta", "0.000001045"), // within 5%, outside top three
	})
	c := New("k", WithPriceRouting())

	cases := []struct {
		name   string
		prefer string
		want   []string
	}{
		{"within 5% moves to front", "Beta", []string{"b/fp8", "a/fp8", "c/fp8"}},
		{"third within 5% moves to front", "Gamma", []string{"c/fp8", "a/fp8", "b/fp8"}},
		{"outside top three unchanged", "Delta", []string{"a/fp8", "b/fp8", "c/fp8"}},
		{"unknown provider unchanged", "Nobody", []string{"a/fp8", "b/fp8", "c/fp8"}},
		{"empty preference unchanged", "", []string{"a/fp8", "b/fp8", "c/fp8"}},
	}
	for _, tc := range cases {
		got := orderTags(c.providerOrder(ChatOptions{Model: model, PreferProvider: tc.prefer}, c.ignoredProviders()))
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestProviderOrderRejectsOverFivePercent(t *testing.T) {
	model := DeepSeekCoder
	writeEndpointCache(t, model, []endpointInfo{
		pricedEndpoint("a/fp8", "Alpha", "0.000001"),
		pricedEndpoint("b/fp8", "Beta", "0.00000106"), // 6% over cheapest
		pricedEndpoint("c/fp8", "Gamma", "0.00000107"),
	})
	c := New("k", WithPriceRouting())
	got := orderTags(c.providerOrder(ChatOptions{Model: model, PreferProvider: "Beta"}, c.ignoredProviders()))
	want := []string{"a/fp8", "b/fp8", "c/fp8"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestProviderOrderOnlyFlash1214(t *testing.T) {
	model := "other/model"
	writeEndpointCache(t, model, []endpointInfo{
		pricedEndpoint("a/fp8", "Alpha", "0.000001"),
		pricedEndpoint("b/fp8", "Beta", "0.00000101"),
	})
	c := New("k", WithPriceRouting())
	got := orderTags(c.providerOrder(ChatOptions{Model: model, PreferProvider: "Beta"}, c.ignoredProviders()))
	want := []string{"a/fp8", "b/fp8"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("other model changed: got %v, want %v", got, want)
	}
}

func TestProviderOrderCheapModeForcesPriceOrder(t *testing.T) {
	model := DeepSeekCoder
	writeEndpointCache(t, model, []endpointInfo{
		pricedEndpoint("a/fp8", "Alpha", "0.000001"),
		pricedEndpoint("b/fp8", "Beta", "0.00000101"),
	})
	t.Setenv("OPEN_AGENT_PROVIDER_MODE", "cheap")
	c := New("k", WithPriceRouting())
	got := orderTags(c.providerOrder(ChatOptions{Model: model, PreferProvider: "Beta"}, c.ignoredProviders()))
	want := []string{"a/fp8", "b/fp8"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cheap mode: got %v, want %v", got, want)
	}
}

func TestProviderOrderRespectsIgnoredProviders(t *testing.T) {
	model := DeepSeekCoder
	writeEndpointCache(t, model, []endpointInfo{
		pricedEndpoint("a/fp8", "Alpha", "0.000001"),
		pricedEndpoint("b/fp8", "Beta", "0.00000101"),
		pricedEndpoint("c/fp8", "Gamma", "0.00000102"),
		pricedEndpoint("d/fp8", "Delta", "0.00000103"),
	})
	c := New("k", WithPriceRouting())
	c.markBadProvider("Beta")
	got := orderTags(c.providerOrder(ChatOptions{Model: model, PreferProvider: "Beta"}, c.ignoredProviders()))
	want := []string{"a/fp8", "c/fp8"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ignored provider: got %v, want %v", got, want)
	}
}

func TestProviderOrderMatchesNamesAndTagSlugs(t *testing.T) {
	model := DeepSeekCoder
	writeEndpointCache(t, model, []endpointInfo{
		pricedEndpoint("a/fp8", "Alpha", "0.000001"),
		pricedEndpoint("inference-net/fp8", "InferenceNet", "0.00000101"),
		pricedEndpoint("sail-research/fp8", "Sail Research", "0.00000102"),
	})
	c := New("k", WithPriceRouting())
	for _, prefer := range []string{"InferenceNet", "inference-net", "Sail Research", "sail-research"} {
		got := orderTags(c.providerOrder(ChatOptions{Model: model, PreferProvider: prefer}, c.ignoredProviders()))
		if len(got) == 0 || got[0] == "a/fp8" {
			t.Errorf("prefer %q did not move its endpoint to the front: %v", prefer, got)
		}
	}
}

func TestFirstProviderFollowsActualOrder(t *testing.T) {
	model := DeepSeekCoder
	writeEndpointCache(t, model, []endpointInfo{
		pricedEndpoint("a/fp8", "Alpha", "0.000001"),
		pricedEndpoint("inference-net/fp8", "InferenceNet", "0.00000101"),
	})
	c := New("k", WithPriceRouting())
	firstProvider := func(opt ChatOptions) string {
		var first string
		if _, err := c.requestBody(nil, opt, true, &first); err != nil {
			t.Fatal(err)
		}
		return first
	}
	if got := firstProvider(ChatOptions{Model: model}); got != "Alpha" {
		t.Fatalf("first provider = %q, want Alpha", got)
	}
	if got := firstProvider(ChatOptions{Model: model, PreferProvider: "InferenceNet"}); got != "InferenceNet" {
		t.Fatalf("preferred first provider = %q, want InferenceNet", got)
	}
	t.Setenv("OPEN_AGENT_PROVIDER_MODE", "cheap")
	if got := firstProvider(ChatOptions{Model: model, PreferProvider: "InferenceNet"}); got != "Alpha" {
		t.Fatalf("cheap mode first provider = %q, want Alpha", got)
	}
}

func TestBodySendsPreferredOrder(t *testing.T) {
	model := DeepSeekCoder
	writeEndpointCache(t, model, []endpointInfo{
		pricedEndpoint("a/fp8", "Alpha", "0.000001"),
		pricedEndpoint("b/fp8", "Beta", "0.00000101"),
	})
	c := New("k", WithPriceRouting())
	b, err := c.body(nil, ChatOptions{Model: model, PreferProvider: "Beta"}, false)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	prov, _ := m["provider"].(map[string]any)
	if got := prov["order"]; !reflect.DeepEqual(got, []any{"b/fp8", "a/fp8"}) {
		t.Fatalf("order = %v, want [b/fp8 a/fp8]", got)
	}
}
