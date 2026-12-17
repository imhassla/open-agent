package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Every OpenRouter model is served by many upstream providers at very
// different prices: deepseek-v4.1-flash ranged $0.02–$0.60 per M prompt
// tokens and $0.001–$0.014 per M cached ones (2026-12-10). Left to
// OpenRouter's own routing, the same six-task session cost $0.015 on one
// upstream and $0.098 on another. So each request names the cheapest
// providers and can prefer a recent upstream to reuse its prompt cache.

// cheapProviders is how many providers the order names; later ones (then
// OpenRouter's default routing) take over when the first is down or busy.
const cheapProviders = 3

// Share of an agent step's tokens by kind (traces: ~88% of the prompt is
// served from cache; the completion is a few percent of the prompt). A
// provider's score is its price for that mix.
const (
	mixCached     = 0.88
	mixUncached   = 0.12
	mixCompletion = 0.03
)

// endpointsTTL is how long a model's provider prices are reused (memory and
// ~/.open-agent/cache/endpoints).
const endpointsTTL = 24 * time.Hour

type endpointInfo struct {
	Tag          string   `json:"tag"`
	ProviderName string   `json:"provider_name"`
	Quant        string   `json:"quantization"`
	Status       int      `json:"status"`
	Uptime       *float64 `json:"uptime_last_30m"`
	Params       []string `json:"supported_parameters"`
	Pricing      struct {
		Prompt     string `json:"prompt"`
		Completion string `json:"completion"`
		CacheRead  string `json:"input_cache_read"`
	} `json:"pricing"`
}

type priceCache struct {
	mu    sync.Mutex
	byKey map[string]*priceEntry // model → ranked tags
}

type rankedEndpoint struct {
	tag      string
	provider string // OpenRouter provider_name ("InferenceNet"), not the tag slug
	score    float64
}

type priceEntry struct {
	mu    sync.Mutex // serialize refreshes only for this model
	at    time.Time
	tools []rankedEndpoint // ranked, endpoints that take tools
	any   []rankedEndpoint // ranked, all usable endpoints
}

// cheapOrder returns the shared immutable shortlist for this model.
func (c *Client) cheapOrder(model string, tools bool) []rankedEndpoint {
	if !c.priceRouting || c.BaseURL != endpoint || model == "" {
		return nil // off (tests), or another gateway: no provider prices to read
	}
	// Hold the shared lock only to locate a stable per-model entry. A cold
	// endpoint request can take seconds and must not delay other models.
	c.prices.mu.Lock()
	if c.prices.byKey == nil {
		c.prices.byKey = make(map[string]*priceEntry)
	}
	e := c.prices.byKey[model]
	if e == nil {
		e = &priceEntry{}
		c.prices.byKey[model] = e
	}
	c.prices.mu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if time.Since(e.at) > endpointsTTL {
		if eps, err := c.endpoints(model); err == nil {
			e.tools, e.any = rankEndpoints(eps, true), rankEndpoints(eps, false)
			e.at = time.Now()
		} else {
			e.tools, e.any = nil, nil
			e.at = time.Now().Add(-endpointsTTL + 10*time.Minute)
		}
	}
	if tools {
		return e.tools
	}
	return e.any
}

// rankEndpoints orders the endpoints that are up (and take tool calls, when
// tools is set) by their price for an agent step's token mix and returns the
// first cheapProviders endpoints. Spot and flex capacity is skipped (it can be
// preempted mid-run), and so are quantized weights (fullPrecision).
func rankEndpoints(eps []endpointInfo, tools bool) []rankedEndpoint {
	var ss []rankedEndpoint
	for _, e := range eps {
		if e.Tag == "" || e.Status < 0 || (e.Uptime != nil && *e.Uptime < 95) {
			continue
		}
		if strings.Contains(e.Tag, "/spot") || strings.Contains(e.Tag, "/flex") || !fullPrecision(e.Quant) {
			continue
		}
		if tools && !contains(e.Params, "tools") {
			continue
		}
		in, err1 := strconv.ParseFloat(e.Pricing.Prompt, 64)
		out, err2 := strconv.ParseFloat(e.Pricing.Completion, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		cached, err := strconv.ParseFloat(e.Pricing.CacheRead, 64)
		if err != nil || cached <= 0 {
			cached = in // no prompt cache: every prompt token at full price
		}
		ss = append(ss, rankedEndpoint{e.Tag, e.ProviderName, mixCached*cached + mixUncached*in + mixCompletion*out})
	}
	sort.SliceStable(ss, func(i, j int) bool { return ss[i].score < ss[j].score })
	return ss[:min(len(ss), cheapProviders)]
}

// Filter the price-ranked shortlist before considering a warm cache.
// Only Flash 1214 in default mode can move an endpoint ahead of a
// cheaper one, with a 5% ceiling on the estimated blended step price.
func (c *Client) providerOrder(opt ChatOptions, ign []string) []rankedEndpoint {
	var order []rankedEndpoint
	for _, r := range c.cheapOrder(opt.Model, len(opt.Tools) > 0) {
		if !ignoredEndpoint(ign, r) {
			order = append(order, r)
		}
	}
	if os.Getenv("OPEN_AGENT_PROVIDER_MODE") == "" && opt.Model == DeepSeekCoder && opt.PreferProvider != "" {
		for i, r := range order {
			if r.score > order[0].score*1.05 {
				break
			}
			if sameProvider(opt.PreferProvider, r) {
				copy(order[1:i+1], order[:i])
				order[0] = r
				break
			}
		}
	}
	return order
}

func ignoredEndpoint(ign []string, r rankedEndpoint) bool {
	return slices.ContainsFunc(ign, func(name string) bool { return sameProvider(name, r) })
}

// sameProvider matches an OpenRouter provider name ("InferenceNet") against
// an endpoint: by provider_name, or by the tag's slug ("inference-net/fp8").
// Names and slugs differ in punctuation and spacing ("Sail Research" vs
// "sail-research", "InferenceNet" vs "inference-net"), so compare normalized.
func sameProvider(name string, r rankedEndpoint) bool {
	if r.provider != "" && strings.EqualFold(name, r.provider) {
		return true
	}
	n := normProvider(name)
	if n == "" {
		return false
	}
	slug, _, _ := strings.Cut(r.tag, "/")
	return n == normProvider(r.provider) || n == normProvider(slug)
}

// normProvider lowercases and drops everything but letters and digits, so
// provider names and tag slugs compare equal across punctuation and case.
func normProvider(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// fullPrecision reports whether an endpoint serves the model's weights
// uncompressed: fp8 and wider (fp8 is DeepSeek's native format), or a format
// the provider does not state. fp4/mxfp4/fp6 and int4/int8 are quantized —
// the cheapest deepseek providers were fp4.
func fullPrecision(q string) bool {
	switch strings.ToLower(q) {
	case "", "unknown", "fp8", "fp16", "bf16", "fp32":
		return true
	}
	return false
}

func contains(xs []string, x string) bool {
	for _, s := range xs {
		if s == x {
			return true
		}
	}
	return false
}

// endpoints reads model's provider list: from the disk cache when fresh,
// else from OpenRouter (and caches it).
func (c *Client) endpoints(model string) ([]endpointInfo, error) {
	path := ""
	if home, err := os.UserHomeDir(); err == nil {
		path = filepath.Join(home, ".open-agent", "cache", "endpoints", strings.ReplaceAll(model, "/", "__")+".json")
		if st, err := os.Stat(path); err == nil && time.Since(st.ModTime()) < endpointsTTL {
			if data, err := os.ReadFile(path); err == nil {
				if eps, err := parseEndpoints(data); err == nil && len(eps) > 0 {
					return eps, nil
				}
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := strings.TrimSuffix(endpoint, "/chat/completions") + "/models/" + model + "/endpoints"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("endpoints: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	eps, err := parseEndpoints(data)
	if err != nil {
		return nil, err
	}
	if path != "" && len(eps) > 0 {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		_ = os.WriteFile(path, data, 0o644)
	}
	return eps, nil
}

func parseEndpoints(data []byte) ([]endpointInfo, error) {
	var r struct {
		Data struct {
			Endpoints []endpointInfo `json:"endpoints"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	return r.Data.Endpoints, nil
}
