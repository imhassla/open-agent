package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Model slugs on OpenRouter, grouped by family (verified 2026-12-01 against the
// live catalog; the 2026-12 refresh removed every slug the catalog 404s on —
// kimi-k2-thinking, kimi-k2-0905 (expiring), grok-build-0.1, qwen3-max-thinking,
// qwen3.8-max, minimax-m2.1 — see ModelLive for the runtime guard).
const (
	// Kimi (Moonshot)
	ModelFlagship = "moonshotai/kimi-k2.6"      // workhorse: long-horizon coding + multi-agent
	ModelCoder    = "moonshotai/kimi-k2.7-code" // coding-focused, end-to-end programming
	ModelCheap    = "moonshotai/kimi-k2.5"      // cheapest + native multimodal
	// ModelK3 / ModelK31Pro are premium-priced (~4× k2.7-code output) —
	// deliberately NOT in any default role route; pin one explicitly with -m when
	// a task warrants frontier reasoning. kimi's research role now rides the k2.6
	// workhorse (k2-thinking, its old rung, left the catalog).
	ModelK3     = "moonshotai/kimi-k3"       // 2.8T multimodal reasoning flagship, 1M ctx
	ModelK31Pro = "moonshotai/kimi-k3.1-pro" // k3 successor, 1M ctx

	// GLM (Z.AI / Zhipu)
	GLMCoder    = "z-ai/glm-5.3"       // open-weights SOTA coding (2026-08-18); pricier — bench-watch cost/task
	GLMFlagship = "z-ai/glm-5.2"       // large-scale reasoning, 1M ctx
	GLMBase     = "z-ai/glm-5"         // flagship general/base
	GLMCheap    = "z-ai/glm-5.3-flash" // cheap bulk, one generation ahead of 4.7-flash at ~same price

	// Google (Gemini + Gemma)
	GoogleCode  = "google/gemini-3.8-flash"      // long-horizon coding/agents at HALF 3.5-flash's price
	GoogleAsk   = "google/gemini-3.1-flash-lite" // fast + cheap, 1M ctx
	GoogleCheap = "google/gemma-4-26b-a4b-it"    // open-weight cheap bulk

	// Grok (xAI). grok-4.20-multi-agent was dropped: OpenRouter now reports
	// tools:false for it — unusable in a tool-calling loop.
	// grok-build-0.1 (the old coding rung) left the catalog 2026-12; the code and
	// cheap roles ride grok-4.3 (same slug as GrokFlagship).
	GrokFlagship = "x-ai/grok-4.3"  // general workhorse, 1M ctx
	GrokReason   = "x-ai/grok-4.20" // reasoning flagship, 2M ctx
	GrokCode     = "x-ai/grok-4.3"  // coding (same slug as GrokFlagship)

	// DeepSeek (MIT open weights, ~1M ctx). RUGPULL 2026-08-16: the -0813
	// snapshot became the GA release and was repriced to $1.12/$3.35 — the old
	// "snapshot keeps the cheap price" rationale is DEAD, and the bare v4-pro
	// alias ($1.04/$2.09) is now the cheaper of the two. Worker-tier coding
	// moved to v4-flash-0731 (~17× cheaper, re-post-trained for coding/agents);
	// v4-pro serves the reasoning-grade roles. 2026-12: the worker tier moved on
	// to its successor v4.1-flash-1214. Pin the snapshot for reproducible routing.
	DeepSeekCoder  = "deepseek/deepseek-v4.1-flash-1214" // worker-tier coding/agents
	DeepSeekReason = "deepseek/deepseek-v4-pro"          // reasoning-grade (alias; repoint risk accepted)
	DeepSeekCheap  = DeepSeekCoder                       // cheap bulk

	// Qwen (long context; refreshed to the 3.7/3.8 generation 2026-08-15)
	QwenCoder    = "qwen/qwen3-coder-next" // newest coder line, 262K ctx, cheaper than qwen3-coder
	QwenReason   = "qwen/qwen3.8-flash"    // reasoning flash (qwen3-max-thinking left the catalog)
	QwenFlagship = "qwen/qwen3.7-plus"     // balanced general workhorse, 1M ctx
	QwenCheap    = "qwen/qwen3.7-flash"    // very cheap bulk, 1M ctx
	// QwenMax is premium-priced (~$1.4/$4.3 per M) — like ModelK3, deliberately NOT
	// in any default role route; pin it explicitly with -m for frontier-tier tasks.
	QwenMax = "qwen/qwen4-max" // frontier flagship, 1M ctx (replaces qwen3.8-max)

	// MiniMax. m2.5's 2026-08 reprice erased its price edge; M3 costs the same
	// as m2.7 with 1M ctx and a full bench generation of headroom (SWE-Bench
	// Pro 59.0). The planning prior moved m2.1 → m3.1-flash 2026-12 (m2.1 left the
	// catalog; flash is half m3's price, 1M ctx).
	MiniMaxCoder    = "minimax/minimax-m3"         // coding + general
	MiniMaxReason   = "minimax/minimax-m3.1-flash" // reasoning/planning prior
	MiniMaxFlagship = "minimax/minimax-m3"         // general (same slug as coder)

	// Mistral
	MistralCoder    = "mistralai/codestral-2508"                 // coding
	MistralFlagship = "mistralai/mistral-large-2512"             // general + reasoning
	MistralCheap    = "mistralai/mistral-small-3.2-24b-instruct" // cheap bulk

	// OpenAI (added 2026-09-04 after the ~80% price cut): one slug serves every
	// role — the luna tier is worker-priced with strong agentic benches
	// (TAU-Bench 70.7). terra/sol stay pin-only premium like kimi-k3/qwen4-max.
	// NOTE: luna accepts NO temperature/top_p (reasoning-model surface, verified
	// via supported_parameters) — adaptiveForModel must send nothing.
	// (ByteDance Seed was trialed 2026-09-04 and REJECTED by our own bench:
	// 7/7 correct but $0.31/matrix — 5-13× every other family — and slow.)
	// 2026-12-01: gpt-6-luna replaces gpt-5.6-luna — half the price, bench 7/7
	// at $0.0105/matrix vs $0.0221, same no-sampling parameter surface.
	OpenAILuna = "openai/gpt-6-luna"

	// 2026-12-01 bench (7 fixtures, pinned single family, all 7/7 passed):
	// xiaomi $0.0099, tencent $0.0117 — both ADDED as single-slug families.
	// anthropic/claude-haiku-5.5 was 7/7 at $0.0316 = 3.2× the cheapest passing
	// family → REJECTED as a family (like ByteDance Seed above); the slug stays
	// priced so it can be pinned with -m. It accepts NO temperature/top_p
	// (supported_parameters verified) — adaptiveForModel sends nothing for it.
	// Also one-shot-tried with `code -m` (clamp task): meta/muse-ember ok $0.0013,
	// particle-ai/particle-1 ok $0.0013 (pin-only, not families); reflection/
	// beam-1.0-501b-a23b FAILED (HTTP 400 "assistant turn missing its reasoning" —
	// we don't replay its reasoning blocks) — not usable.
	// 2026-12-03 Amazon bench (same 7 fixtures, pinned): amazon/ergo-1.0 7/7 in
	// 4-8 steps but $0.152/matrix ($1/$3 per M) = ~15× the cheapest passing
	// family → pin-only. nova-2-lite-v1 4/7 at $0.385 (re-reads one file, makes a
	// shadow subpackage, edits tests, hits the step cap); nova-lite-v1 0/5 and
	// nova-micro-v1 1/7 — NOT usable as workers. Tool calls parse fine on all
	// four, so the failures are model behavior, not our client.
	AnthropicHaiku = "anthropic/claude-haiku-5.5" // pin-only; 1M ctx, $0.10/$0.50
	TencentHy4     = "tencent/hy4-flash"          // 1M ctx, $0.07/$0.281
	XiaomiMimo     = "xiaomi/mimo-v2.6-flash"     // 1M ctx, $0.14/$0.28
)

// pricing holds [input, output] USD per token for cost estimation (synced to the
// live catalog 2026-12-01; RefreshPricing overwrites it at startup anyway).
var pricing = map[string][2]float64{
	ModelFlagship: {0.00000065, 0.00000341},
	ModelCoder:    {0.00000063, 0.0000035},
	ModelCheap:    {0.0000006, 0.000003},
	ModelK3:       {0.000000192, 0.000016},
	ModelK31Pro:   {0.000000253, 0.0000088},

	GLMCoder:    {0.0000000699, 0.0000014},
	GLMFlagship: {0.000000007, 0.0000058},
	GLMBase:     {0.000001, 0.0000032},
	GLMCheap:    {0.0000000356, 0.0000000815},

	GoogleCode:  {0.000000825, 0.000004125},
	GoogleAsk:   {0.00000025, 0.0000015},
	GoogleCheap: {0.00000009, 0.0000003},

	GrokFlagship: {0.00000125, 0.0000025}, // also GrokCode — same slug
	GrokReason:   {0.00000125, 0.0000025},

	DeepSeekCoder:  {0.000000035, 0.00000022}, // v4.1-flash (also DeepSeekCheap — same slug)
	DeepSeekReason: {0.000000888188, 0.0000015082},

	QwenCoder:    {0.00000012, 0.0000008},
	QwenReason:   {0.00000015, 0.00000047},
	QwenFlagship: {0.00000032, 0.00000128},
	QwenCheap:    {0.00000003, 0.00000013},
	QwenMax:      {0.000001425, 0.000004275},

	MiniMaxCoder:  {0.0000003, 0.0000012}, // m3 (also MiniMaxFlagship — same slug)
	MiniMaxReason: {0.00000015, 0.0000006},

	MistralCoder:    {0.0000003, 0.0000009},
	MistralFlagship: {0.0000005, 0.0000015},
	MistralCheap:    {0.000000075, 0.0000002},

	OpenAILuna: {0.0000001, 0.0000005}, // gpt-6-luna, 2026-12

	AnthropicHaiku: {0.0000001, 0.0000005},
	TencentHy4:     {0.00000007, 0.000000281},
	XiaomiMimo:     {0.00000014, 0.00000028},
}

var pricingMu sync.RWMutex

// liveCatalog is the set of slugs the last successful RefreshPricing saw in the
// OpenRouter catalog (rows whose expiration_date already passed are excluded).
// nil = never fetched, in which case every slug counts as live — an offline or
// failed fetch must not make the router refuse anything.
var liveCatalog map[string]bool

// SetLiveCatalog installs the live-slug set (nil clears it → everything live).
// RefreshPricing calls it; tests call it directly to run without network.
func SetLiveCatalog(slugs []string) {
	pricingMu.Lock()
	defer pricingMu.Unlock()
	if slugs == nil {
		liveCatalog = nil
		return
	}
	liveCatalog = make(map[string]bool, len(slugs))
	for _, s := range slugs {
		liveCatalog[s] = true
	}
}

// visionModels are the slugs whose catalog row lists image input (nil = the
// catalog was never fetched).
var visionModels map[string]bool

// SupportsImages reports whether a model accepts image input per the live
// catalog. Unknown (catalog never fetched) counts as yes: the provider's own
// error is clearer than refusing a model that may well take images.
func SupportsImages(slug string) bool {
	pricingMu.RLock()
	defer pricingMu.RUnlock()
	return visionModels == nil || visionModels[slug]
}

// contextLengths are the catalog's context windows in tokens (nil = the
// catalog was never fetched).
var contextLengths map[string]int

// ContextLength is a model's context window in tokens per the live catalog,
// 0 when unknown.
func ContextLength(slug string) int {
	pricingMu.RLock()
	defer pricingMu.RUnlock()
	return contextLengths[slug]
}

// SetContextLength records a model's window (tests, and callers that know
// it better than the catalog).
func SetContextLength(slug string, tokens int) {
	pricingMu.Lock()
	defer pricingMu.Unlock()
	if contextLengths == nil {
		contextLengths = map[string]int{}
	}
	contextLengths[slug] = tokens
}

// Page sizes for web_fetch: one fetched part may take about a 32nd of the
// model's window (at ~3.5 characters per token), between a floor that still
// holds a typical README section and a ceiling that keeps a page from
// crowding out the task. Every later step re-sends it: traces showed two
// 40 KB parts take a prompt from 6.5K to 32K tokens for a version lookup, so
// the ceiling is 20 KB and a longer page is read on with start.
const (
	FetchCharsDefault = 12000 // window unknown
	fetchCharsMin     = 6000
	fetchCharsMax     = 20000
)

// FetchChars is how many characters of a page web_fetch returns per call
// for a model.
func FetchChars(slug string) int {
	n := ContextLength(slug)
	if n <= 0 {
		return FetchCharsDefault
	}
	return min(max(n*7/64, fetchCharsMin), fetchCharsMax)
}

// ModelLive reports whether slug is servable per the last fetched catalog.
// Unknown = live when the catalog was never fetched (offline / fetch failed).
func ModelLive(slug string) bool {
	pricingMu.RLock()
	defer pricingMu.RUnlock()
	return liveCatalog == nil || liveCatalog[slug]
}

// CheckPinnedModel fails fast on an explicit -m / --plan-model pin to a slug the
// live catalog no longer lists, instead of a 404 mid-run. flag names the option
// for the message. Empty slug and an unfetched catalog pass.
func CheckPinnedModel(flag, slug string) error {
	if slug == "" || ModelLive(slug) {
		return nil
	}
	return fmt.Errorf("%s %q is no longer available on OpenRouter (not in the live catalog) — pick a live slug", flag, slug)
}

// WebSearchModel is the grounded web-search backend for the web_search tool:
// Perplexity Sonar returns current, cited answers (message.annotations) at ~$0.005/query.
const WebSearchModel = "perplexity/sonar"

// PriceRank orders models by list price for the cost-ladder router: the sum of
// per-token input+output prices. Models with no pricing data rank LAST (never
// preferred over a known-price model) — this includes :free variants, which are
// deliberately absent from the table since the ladder dropped the free tier;
// they are only reachable via an explicit -m pin, which bypasses ranking.
func PriceRank(model string) float64 {
	pricingMu.RLock()
	p, ok := pricing[model]
	pricingMu.RUnlock()
	if !ok {
		return math.MaxFloat64
	}
	return p[0] + p[1]
}

// OutputPricePerToken returns the per-token completion price (0 when unknown),
// for budget-driven completion clamps.
func OutputPricePerToken(model string) float64 {
	pricingMu.RLock()
	p, ok := pricing[model]
	pricingMu.RUnlock()
	if !ok {
		return 0
	}
	return p[1]
}

// CostUSD estimates request cost from token counts. Returns 0 for unknown models.
func CostUSD(model string, promptTokens, completionTokens int) float64 {
	pricingMu.RLock()
	p, ok := pricing[model]
	pricingMu.RUnlock()
	if !ok {
		return 0
	}
	return float64(promptTokens)*p[0] + float64(completionTokens)*p[1]
}

// KnownModel reports whether a slug has pricing metadata (i.e. is a recognized model).
func KnownModel(model string) bool {
	pricingMu.RLock()
	_, ok := pricing[model]
	pricingMu.RUnlock()
	return ok
}

// RefreshPricing pulls the live OpenRouter /models catalog and updates the pricing
// table so any routed slug (incl. --model overrides and newly-added models) is
// costed accurately instead of silently estimating $0. Best-effort: a fetch/parse
// error leaves the static table in place. Call once at startup before workers run.
func RefreshPricing(ctx context.Context, c *Client) error {
	url := strings.Replace(c.BaseURL, "/chat/completions", "/models", 1)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil // best-effort
	}
	var out struct {
		Data []struct {
			ID             string `json:"id"`
			ExpirationDate string `json:"expiration_date"`
			ContextLength  int    `json:"context_length"`
			Architecture   struct {
				InputModalities []string `json:"input_modalities"`
			} `json:"architecture"`
			Pricing struct {
				Prompt     string `json:"prompt"`
				Completion string `json:"completion"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &out) != nil {
		return nil
	}
	var live []string
	for _, m := range out.Data {
		if exp, err := time.Parse("2006-01-02", m.ExpirationDate); err == nil && !exp.AddDate(0, 0, 1).After(time.Now()) {
			continue // still listed, but past its expiration day
		}
		live = append(live, m.ID)
	}
	if len(live) > 0 { // an empty/garbled catalog must not mark everything dead
		SetLiveCatalog(live)
		vision := map[string]bool{}
		for _, m := range out.Data {
			for _, mod := range m.Architecture.InputModalities {
				if mod == "image" {
					vision[m.ID] = true
				}
			}
		}
		ctxLen := map[string]int{}
		for _, m := range out.Data {
			if m.ContextLength > 0 {
				ctxLen[m.ID] = m.ContextLength
			}
		}
		pricingMu.Lock()
		visionModels = vision
		contextLengths = ctxLen
		pricingMu.Unlock()
	}
	pricingMu.Lock()
	defer pricingMu.Unlock()
	for _, m := range out.Data {
		in, _ := strconv.ParseFloat(m.Pricing.Prompt, 64)
		comp, _ := strconv.ParseFloat(m.Pricing.Completion, 64)
		// Zero-priced catalog rows are skipped ON PURPOSE: a glitched/free 0/0
		// entry must never clobber a real static price for a paid model. :free
		// slugs therefore stay out of the table (see PriceRank's contract).
		if in > 0 || comp > 0 {
			pricing[m.ID] = [2]float64{in, comp}
		}
	}
	return nil
}
