package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
// providers, in a fixed order: the run stays on one upstream, which keeps its
// prompt cache warm, and that upstream is the cheapest one for agent work.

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
	Tag     string   `json:"tag"`
	Quant   string   `json:"quantization"`
	Status  int      `json:"status"`
	Uptime  *float64 `json:"uptime_last_30m"`
	Params  []string `json:"supported_parameters"`
	Pricing struct {
		Prompt     string `json:"prompt"`
		Completion string `json:"completion"`
		CacheRead  string `json:"input_cache_read"`
	} `json:"pricing"`
}

type priceCache struct {
	mu    sync.Mutex
	byKey map[string]priceEntry // model → ranked tags
}

type priceEntry struct {
	at    time.Time
	tools []string // ranked, endpoints that take tools
	any   []string // ranked, all usable endpoints
}

// cheapOrder returns the tags of the cheapest usable providers of model, best
// first; nil when the prices are unknown (then OpenRouter routes as usual).
func (c *Client) cheapOrder(model string, tools bool) []string {
	if !c.priceRouting || c.BaseURL != endpoint || model == "" {
		return nil // off (tests), or another gateway: no provider prices to read
	}
	c.prices.mu.Lock()
	defer c.prices.mu.Unlock()
	if c.prices.byKey == nil {
		c.prices.byKey = map[string]priceEntry{}
	}
	e, ok := c.prices.byKey[model]
	if !ok || time.Since(e.at) > endpointsTTL {
		if eps, err := c.endpoints(model); err == nil {
			e = priceEntry{at: time.Now(), tools: rankEndpoints(eps, true), any: rankEndpoints(eps, false)}
		} else {
			e = priceEntry{at: time.Now().Add(-endpointsTTL + 10*time.Minute)} // retry in 10 minutes
		}
		c.prices.byKey[model] = e
	}
	order := e.any
	if tools {
		order = e.tools
	}
	return order
}

// rankEndpoints orders the endpoints that are up (and take tool calls, when
// tools is set) by their price for an agent step's token mix and returns the
// first cheapProviders tags. Spot and flex capacity is skipped (it can be
// preempted mid-run), and so are quantized weights (fullPrecision).
func rankEndpoints(eps []endpointInfo, tools bool) []string {
	type scored struct {
		tag   string
		score float64
	}
	var ss []scored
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
		ss = append(ss, scored{e.Tag, mixCached*cached + mixUncached*in + mixCompletion*out})
	}
	sort.SliceStable(ss, func(i, j int) bool { return ss[i].score < ss[j].score })
	var tags []string
	for _, s := range ss {
		if len(tags) == cheapProviders {
			break
		}
		tags = append(tags, s.tag)
	}
	return tags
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
