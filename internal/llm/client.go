// Package llm is a minimal OpenRouter chat-completions client.
// Wire types are OpenAI-compatible (the format OpenRouter exposes).
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const endpoint = "https://openrouter.ai/api/v1/chat/completions"

const maxRetries = 4

type Client struct {
	APIKey  string
	BaseURL string // defaults to endpoint; overridable for tests
	HTTP    *http.Client
	sem     chan struct{} // optional global in-flight concurrency cap

	// Providers that failed mid-generation recently (OpenRouter upstream name →
	// expiry). Every request sends them as provider.ignore so the router picks
	// another upstream instead of handing the same dead one back on each retry.
	badMu sync.Mutex
	bad   map[string]time.Time

	priceRouting bool       // WithPriceRouting
	prices       priceCache // provider prices per model (providers.go)
}

// badProviderTTL bounds how long a failed upstream is avoided; capacity comes
// back, and pinning the ignore list forever would shrink the routing pool.
const badProviderTTL = 10 * time.Minute

func (c *Client) markBadProvider(name string) {
	if name == "" {
		return
	}
	c.badMu.Lock()
	defer c.badMu.Unlock()
	if c.bad == nil {
		c.bad = map[string]time.Time{}
	}
	c.bad[name] = time.Now().Add(badProviderTTL)
}

// ignoredProviders returns the live ignore list (sorted, expired entries pruned).
func (c *Client) ignoredProviders() []string {
	c.badMu.Lock()
	defer c.badMu.Unlock()
	now := time.Now()
	var out []string
	for name, until := range c.bad {
		if now.After(until) {
			delete(c.bad, name)
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Option configures a Client.
type Option func(*Client)

// WithConcurrency caps the number of simultaneous in-flight requests across all
// goroutines sharing this client (defense-in-depth against subagent fan-out).
func WithConcurrency(n int) Option {
	return func(c *Client) {
		if n > 0 {
			c.sem = make(chan struct{}, n)
		}
	}
}

// WithPriceRouting sends each request to the cheapest providers of its model
// (providers.go). The program turns it on; a bare client (tests) never reads
// provider prices.
func WithPriceRouting() Option { return func(c *Client) { c.priceRouting = true } }

// WithBaseURL overrides the API endpoint (used by tests to point at httptest).
func WithBaseURL(u string) Option { return func(c *Client) { c.BaseURL = u } }

func New(apiKey string, opts ...Option) *Client {
	c := &Client{
		APIKey:  apiKey,
		BaseURL: endpoint,
		HTTP: &http.Client{
			Timeout: 300 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 32,
				IdleConnTimeout:     90 * time.Second,
				ForceAttemptHTTP2:   true,
			},
		},
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// ---- wire types ----

type Message struct {
	Role        string       `json:"role"`
	Content     string       `json:"content,omitempty"`
	ToolCalls   []ToolCall   `json:"tool_calls,omitempty"`
	ToolCallID  string       `json:"tool_call_id,omitempty"`
	Name        string       `json:"name,omitempty"`
	Annotations []Annotation `json:"annotations,omitempty"` // web-search citations (Sonar / :online)
	// Interleaved-thinking passthrough (see reasoning.go): OpenRouter returns the
	// model's thinking as `reasoning` (plaintext) and `reasoning_details` (ordered
	// typed blocks). ReasoningDetails is kept as raw bytes so the non-streaming
	// capture is byte-verbatim — the docs forbid rearranging or modifying the
	// block sequence when passing it back. body() sends these fields only to
	// models whose lab mandates replay (minimax/…) and strips them otherwise.
	Reasoning        string          `json:"reasoning,omitempty"`
	ReasoningDetails json.RawMessage `json:"reasoning_details,omitempty"`
	// Images attached to a user message (pasted in the session). Sent as
	// OpenAI-style content parts (see wireMessages); never persisted — a saved
	// transcript keeps the "[Image #N]" text markers only.
	Images []ImagePart `json:"-"`
}

// ImagePart is one attached image.
type ImagePart struct {
	MIME string
	Data []byte
}

// wireMessages converts messages for the request body: a message with images
// gets a content ARRAY (text part + image_url data-URI parts); every other
// message is sent as is.
func wireMessages(msgs []Message) any {
	// Keep the common text-only path as a typed slice. Boxing every
	// message in an interface copies the entire history on each request.
	if msgs == nil {
		return []Message{} // preserve [] rather than null on the wire
	}
	for i := range msgs {
		if len(msgs[i].Images) != 0 {
			return multipartMessages(msgs)
		}
	}
	return msgs
}

func multipartMessages(msgs []Message) []any {
	out := make([]any, len(msgs))
	for i, m := range msgs {
		if len(m.Images) == 0 {
			out[i] = m
			continue
		}
		parts := []map[string]any{{"type": "text", "text": m.Content}}
		for _, img := range m.Images {
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{
				"url": "data:" + img.MIME + ";base64," + base64.StdEncoding.EncodeToString(img.Data)}})
		}
		out[i] = map[string]any{"role": m.Role, "content": parts}
	}
	return out
}

// Annotation is a web-search source citation returned by grounded models.
type Annotation struct {
	Type        string `json:"type"`
	URLCitation struct {
		URL   string `json:"url"`
		Title string `json:"title"`
	} `json:"url_citation"`
}

// Citation is a flattened source (url+title) from a grounded search response.
type Citation struct {
	URL   string
	Title string
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON-encoded string
}

type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type Usage struct {
	PromptTokens        int     `json:"prompt_tokens"`
	CompletionTokens    int     `json:"completion_tokens"`
	TotalTokens         int     `json:"total_tokens"`
	Cost                float64 `json:"cost"`           // OpenRouter-reported USD, when available
	CacheDiscount       float64 `json:"cache_discount"` // OpenRouter prompt-cache savings, when available
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"` // prompt tokens served from cache
	} `json:"prompt_tokens_details"`
}

// CachedTokens reports how many prompt tokens were served from the provider's
// prompt cache (0 when unknown).
func (u Usage) CachedTokens() int { return u.PromptTokensDetails.CachedTokens }

// EffectiveTotal reports the token count to record for this call: the
// provider-reported TotalTokens when it is positive, else the prompt+completion
// sum. Providers occasionally omit the total (0) or report a negative sentinel;
// every accounting path must use this so emitted event totals and
// budget.ChargeUsage's ledger (which applies the same non-positive fallback)
// always agree.
func (u Usage) EffectiveTotal() int {
	if u.TotalTokens > 0 {
		return u.TotalTokens
	}
	return u.PromptTokens + u.CompletionTokens
}

type Response struct {
	Message      Message
	FinishReason string
	Usage        Usage
	Model        string
	Provider     string // the upstream that served it, when OpenRouter says
}

// Citations flattens the message's web-search annotations into (url,title) pairs.
func (r *Response) Citations() []Citation {
	var out []Citation
	for _, a := range r.Message.Annotations {
		if a.URLCitation.URL != "" {
			out = append(out, Citation{URL: a.URLCitation.URL, Title: a.URLCitation.Title})
		}
	}
	return out
}

type ChatOptions struct {
	Model       string
	Temperature float64 // 0 = provider default; NEGATIVE = send an explicit 0.0 (greedy — DeepSeek's official coding setting)
	TopP        float64 // 0 = provider default
	TopK        int     // 0 = provider default
	MaxTokens   int
	Tools       []Tool
	// JSONObject requests a structured JSON response (OpenRouter response_format).
	// Models that don't support it ignore it, so callers must still parse defensively.
	JSONObject bool
	// ReasoningEffort, when set, is sent as OpenRouter's unified reasoning knob
	// ({"reasoning":{"effort":...}}): minimal|low|medium|high. Reasoning tokens
	// count against MaxTokens — callers raising effort must raise that too
	// (EffortMaxTokens).
	ReasoningEffort string
	// DetectLoops watches the reply for a repetition loop: a streamed one is
	// cut off as soon as the loop is plain, a non-streamed one is checked when
	// it arrives; either comes back with FinishRepetition. For the agent loop,
	// which drops such a reply and retries — callers that cannot handle an
	// empty reply leave it off.
	DetectLoops bool
	// PreferProvider holds the previous step's upstream. Default Flash
	// routing can reuse it within a bounded premium. Explicit pin mode
	// prefers it even outside the price-ranked shortlist.
	PreferProvider string
}

// ReasoningEfforts are the accepted --effort / --plan-effort values.
var ReasoningEfforts = []string{"minimal", "low", "medium", "high"}

// EffortMaxTokens raises a completion allowance so the effort level's thinking
// fits next to the actual output: a 2048-token planner at effort high would
// otherwise spend the whole allowance reasoning and return a truncated plan.
func EffortMaxTokens(base int, effort string) int {
	floor := map[string]int{"medium": 8192, "high": 16384}[effort]
	return max(base, floor)
}

// StreamHandler receives incremental assistant text as it arrives.
type StreamHandler func(textDelta string)

func (c *Client) body(msgs []Message, opt ChatOptions, stream bool) ([]byte, error) {
	return c.requestBody(msgs, opt, stream, nil)
}

// Save the requested first provider for this exact attempt. A concurrent
// failure can change the ignore list before a stream stalls.
func (c *Client) requestBody(msgs []Message, opt ChatOptions, stream bool, first *string) ([]byte, error) {
	if opt.MaxTokens == 0 {
		opt.MaxTokens = 4096
	}
	// Reasoning replay is per-model (reasoning.go): MiniMax mandates sending prior
	// thinking back verbatim; Qwen mandates the opposite; others may 400 on the
	// unknown field. stripReasoning copies before zeroing, so the caller's history
	// keeps the captured thinking for when a replay model IS called with it.
	if !replayReasoningFor(opt.Model) {
		msgs = stripReasoning(msgs)
	}
	m := map[string]any{
		"model":      opt.Model,
		"messages":   wireMessages(msgs),
		"max_tokens": opt.MaxTokens,
		// Always request usage accounting so the non-streaming path also gets cost.
		"usage": map[string]any{"include": true},
	}
	if len(opt.Tools) > 0 {
		m["tools"] = opt.Tools
	}
	if opt.ReasoningEffort != "" {
		m["reasoning"] = map[string]any{"effort": opt.ReasoningEffort}
	}
	if opt.Temperature > 0 {
		m["temperature"] = opt.Temperature
	} else if opt.Temperature < 0 {
		m["temperature"] = 0.0 // explicit greedy (e.g. DeepSeek's official coding recommendation)
	}
	if opt.TopP > 0 {
		m["top_p"] = opt.TopP
	}
	if opt.TopK > 0 {
		m["top_k"] = opt.TopK
	}
	if opt.JSONObject {
		m["response_format"] = map[string]any{"type": "json_object"}
	}
	prov := map[string]any{}
	ign := c.ignoredProviders()
	if len(ign) > 0 {
		prov["ignore"] = ign
	}
	switch os.Getenv("OPEN_AGENT_PROVIDER_MODE") {
	case "", "cheap":
		if ranked := c.providerOrder(opt, ign); len(ranked) > 0 {
			if first != nil {
				*first = ranked[0].provider
				if *first == "" {
					*first, _, _ = strings.Cut(ranked[0].tag, "/")
				}
			}
			order := make([]string, len(ranked))
			for i, r := range ranked {
				order[i] = r.tag
			}
			prov["order"] = order
			prov["allow_fallbacks"] = true
		}
	case "pin":
		if p := opt.PreferProvider; p != "" && !slices.Contains(ign, p) {
			prov["order"] = []string{p}
			prov["allow_fallbacks"] = true
		}
	case "price":
		prov["sort"] = "price"
	}
	if len(prov) > 0 {
		m["provider"] = prov
	}
	if stream {
		m["stream"] = true
		m["stream_options"] = map[string]any{"include_usage": true}
	}
	return json.Marshal(m)
}

func (c *Client) newRequest(ctx context.Context, body []byte, stream bool) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Content-Type", "application/json")
	// OpenRouter attribution headers (optional). Override via env for a fork.
	referer := os.Getenv("OPENROUTER_REFERER")
	if referer == "" {
		referer = "https://github.com/open-agent/open-agent"
	}
	req.Header.Set("HTTP-Referer", referer)
	req.Header.Set("X-Title", "open-agent")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	return req, nil
}

// acquire/release bound concurrent in-flight requests when WithConcurrency is set.
func (c *Client) acquire(ctx context.Context) error {
	if c.sem == nil {
		return nil
	}
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) release() {
	if c.sem != nil {
		<-c.sem
	}
}

// Chat performs one non-streaming request, retrying classified-retryable failures.
// The concurrency slot is acquired per attempt (inside doChat), not for the whole
// call, so backoff sleeps don't occupy a slot and starve healthy requests.
func (c *Client) Chat(ctx context.Context, msgs []Message, opt ChatOptions) (*Response, error) {
	var lastErr error
	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			if !backoff(ctx, attempt-1, retryAfter(lastErr)) {
				return nil, ctx.Err()
			}
		}
		// Rebuilt per attempt: a provider marked bad by the previous attempt
		// must be in this one's ignore list.
		body, err := c.body(msgs, opt, false)
		if err != nil {
			return nil, err
		}
		resp, retryable, err := c.doChat(ctx, body, opt.Model, opt.DetectLoops)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !retryable {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%s: chat failed after %d attempts: %w", opt.Model, maxRetries, lastErr)
}

// doChat runs one attempt. Returns (resp,_,nil) on success, (nil,retryable,err) on failure.
func (c *Client) doChat(ctx context.Context, body []byte, model string, detectLoops bool) (*Response, bool, error) {
	if err := c.acquire(ctx); err != nil {
		return nil, false, err
	}
	defer c.release()
	req, err := c.newRequest(ctx, body, false)
	if err != nil {
		return nil, false, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, true, err // transport errors are retryable
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	dumpExchange(body, data)

	if resp.StatusCode != http.StatusOK {
		ae := classify(resp.StatusCode, resp.Header, data)
		ae.Model = model
		return nil, ae.Retryable(), ae
	}
	// A 200 with an empty/whitespace-only body is a provider hiccup (observed on
	// saturated free-tier workers), not a protocol error — retry it instead of
	// failing the run with a terminal decode error.
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, true, &APIError{Kind: ErrServer, Status: 200, Model: model, Body: "empty response body"}
	}

	var cr struct {
		Choices []struct {
			Message      Message        `json:"message"`
			FinishReason string         `json:"finish_reason"`
			NativeFinish string         `json:"native_finish_reason"`
			Error        *embeddedError `json:"error"`
		} `json:"choices"`
		Usage    Usage          `json:"usage"`
		Model    string         `json:"model"`
		Provider string         `json:"provider"`
		Error    *embeddedError `json:"error"`
	}
	if err := json.Unmarshal(data, &cr); err != nil {
		return nil, false, fmt.Errorf("%s: decode response: %w (body: %s)", model, err, truncate(string(data), 200))
	}
	if cr.Error != nil {
		ae := classifyEmbedded(rawErrCode(cr.Error.Code), cr.Error.Message)
		ae.Model = model
		if ae.Retryable() {
			c.markBadProvider(cr.Provider)
		}
		return nil, ae.Retryable(), ae
	}
	if len(cr.Choices) == 0 {
		return nil, true, fmt.Errorf("%s: response had no choices", model)
	}
	if ae := choiceError(cr.Choices[0].FinishReason, cr.Choices[0].Error); ae != nil {
		ae.Model = model
		if ae.Retryable() {
			c.markBadProvider(cr.Provider)
		}
		return nil, ae.Retryable(), ae
	}
	if cr.Model == "" {
		cr.Model = model // fall back to the requested slug (streaming path does the same)
	}
	if reasoningReplayDisabled() {
		// Kill-switch also stops CAPTURE, so no reasoning bytes enter history or
		// session files while the feature is neutralized.
		cr.Choices[0].Message.Reasoning = ""
		cr.Choices[0].Message.ReasoningDetails = nil
	}
	if detectLoops && len(cr.Choices[0].Message.ToolCalls) == 0 && Looping(cr.Choices[0].Message.Content) {
		// Paid for already, but the text is garbage: the caller drops it.
		cr.Choices[0].Message.Role = "assistant"
		return &Response{Message: cr.Choices[0].Message, FinishReason: FinishRepetition,
			Usage: cr.Usage, Model: cr.Model}, false, nil
	}
	return &Response{
		Message:      cr.Choices[0].Message,
		FinishReason: normalizeFinish(cr.Choices[0].FinishReason, cr.Choices[0].NativeFinish),
		Usage:        cr.Usage,
		Model:        cr.Model,
		Provider:     cr.Provider,
	}, false, nil
}

// embeddedError is the error object OpenRouter tunnels inside a 200 body: at
// the top level, or — for a provider that failed mid-generation — on the choice
// next to finish_reason "error" and whatever partial message it got that far.
type embeddedError struct {
	Message string          `json:"message"`
	Code    json.RawMessage `json:"code"` // int or string depending on provider
}

// normalizeFinish reports "length" whenever the PROVIDER cut the completion at
// max_tokens, even if OpenRouter's normalized finish_reason says otherwise:
// amazon/ergo-1.0 spent its whole budget reasoning and came back as
// finish_reason "tool_calls" with native_finish_reason "length" and the call's
// arguments truncated to "{}" — which the agent then executed as a real call.
func normalizeFinish(finish, native string) string {
	switch strings.ToLower(native) {
	case "length", "max_tokens", "max_output_tokens":
		return "length"
	}
	return finish
}

// choiceError turns a failed choice into a typed error. The partial message
// beside it is garbage, not a response: observed deepseek-v4-flash via a
// provider with "no capacity available" answering 200 + finish_reason "error"
// + a truncated tool call `{"arguments":,"name":"batch"` — which the agent
// then dispatched as a malformed call and the model spent 50 steps retrying.
func choiceError(finish string, e *embeddedError) *APIError {
	if e == nil && finish != "error" {
		return nil
	}
	if e == nil {
		return &APIError{Kind: ErrServer, Status: 200, Body: "finish_reason error without detail"}
	}
	return classifyEmbedded(rawErrCode(e.Code), e.Message)
}

type streamChunk struct {
	Error    *embeddedError `json:"error"`
	Provider string         `json:"provider"`
	Choices  []struct {
		Error *embeddedError `json:"error"`
		Delta struct {
			Content string `json:"content"`
			// Interleaved-thinking deltas: `reasoning` text chunks concatenate;
			// `reasoning_details` elements accumulate via reasoningAcc (merge by
			// block index, arrival order preserved — see reasoning.go).
			Reasoning        string            `json:"reasoning"`
			ReasoningDetails []json.RawMessage `json:"reasoning_details"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
		NativeFinish *string `json:"native_finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage"`
	Model string `json:"model"` // actual model from server (OpenRouter may route differently)
}

// ChatStream performs a streaming request, invoking onText for each text delta,
// and returns the fully assembled response. Retryable failures can be retried
// only until text has reached onText. The concurrency slot is acquired per
// attempt (inside the retry loop), not for the whole call, so backoff sleeps
// don't occupy a slot and starve healthy requests.
func (c *Client) ChatStream(ctx context.Context, msgs []Message, opt ChatOptions, onText StreamHandler) (*Response, error) {
	var stream io.Reader // buffered reader over the response body (first byte already peeked)
	var lastErr error
	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			if !backoff(ctx, attempt-1, retryAfter(lastErr)) {
				return nil, ctx.Err()
			}
		}
		var first string
		body, err := c.requestBody(msgs, opt, true, &first)
		if err != nil {
			return nil, err
		}
		// Acquire slot per attempt so backoff sleeps don't hold it.
		if err := c.acquire(ctx); err != nil {
			return nil, err
		}
		// A provider that takes the request and then sends nothing would hold
		// the step until the 300 s client timeout, then get it again on the
		// retry: the attempt is cut when no data arrives in time (stallWatch)
		// and that provider is skipped for a while.
		actx, acancel := context.WithCancel(ctx)
		watch := newStallWatch(acancel)
		req, err := c.newRequest(actx, body, true)
		if err != nil {
			watch.stop()
			acancel()
			c.release()
			return nil, err
		}
		r, err := c.HTTP.Do(req)
		if err != nil {
			watch.stop()
			acancel()
			c.release()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			c.markBadProvider(first)
			lastErr = watch.explain(err)
			continue
		}
		if r.StatusCode != http.StatusOK {
			data, _ := io.ReadAll(r.Body)
			r.Body.Close()
			watch.stop()
			acancel()
			c.release()
			ae := classify(r.StatusCode, r.Header, data)
			ae.Model = opt.Model
			if !ae.Retryable() {
				return nil, ae
			}
			lastErr = ae
			continue
		}
		// A 200 that ends before its first byte (empty body) is a provider hiccup,
		// not a protocol error — retry it instead of returning garbage. Peek(1)
		// blocks only until the FIRST byte, so live streaming latency is
		// untouched (a whole-body read here would silently turn streaming into
		// buffered replay).
		br := bufio.NewReader(r.Body)
		if _, perr := br.Peek(1); perr != nil {
			r.Body.Close()
			watch.stop()
			acancel()
			c.release()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if watch.stalled.Load() {
				c.markBadProvider(first)
				lastErr = watch.explain(perr)
				continue
			}
			lastErr = &APIError{Kind: ErrServer, Status: 200, Model: opt.Model, Body: "empty response body"}
			continue
		}
		stream = br
		// The slot stays held through the read, like doChat. A provider that
		// fails mid-generation (choice error / finish_reason "error") is a
		// retryable failure like a 5xx — but only while nothing has been shown
		// to the user yet; once text has streamed out, a silent retry would
		// print the answer twice, so that case surfaces as the error.
		out, emitted, rerr := c.readStream(stream, body, opt, onText, watch)
		r.Body.Close()
		watch.stop()
		acancel()
		c.release()
		if ae, ok := rerr.(*APIError); ok && ae.Retryable() && !emitted {
			lastErr = ae
			continue
		}
		if rerr != nil && watch.stalled.Load() && ctx.Err() == nil {
			p := first
			if out != nil && out.Provider != "" {
				p = out.Provider
			}
			c.markBadProvider(p)
			if !emitted {
				lastErr = watch.explain(rerr)
				continue
			}
			return out, watch.explain(rerr)
		}
		return out, rerr
	}
	return nil, fmt.Errorf("%s: stream failed after %d attempts: %w", opt.Model, maxRetries, lastErr)
}

// readStream assembles one SSE response. emitted reports whether any text
// reached onText (the caller must not retry transparently after that).
func (c *Client) readStream(stream io.Reader, body []byte, opt ChatOptions, onText StreamHandler, watch *stallWatch) (_ *Response, emitted bool, _ error) {
	var rawStream bytes.Buffer
	if dumpDir() != "" {
		stream = io.TeeReader(stream, &rawStream)
		defer func() { dumpExchange(body, rawStream.Bytes()) }()
	}

	var content strings.Builder
	// Parallel calls interleave. Build each argument once without copying
	// the entire prefix for every small SSE fragment.
	type partialCall struct {
		ToolCall
		args strings.Builder
	}
	conflicts := func(prev, next string) bool {
		return next != "" && prev != "" && prev != next
	}
	toolAcc := map[int]*partialCall{}
	var rAcc reasoningAcc
	captureReasoning := !reasoningReplayDisabled() // kill-switch stops capture too
	var usage Usage
	var finish, native string
	model := opt.Model // actual model from server (may differ from request due to routing)
	var provider string

	// A reply stuck in a loop is abandoned the moment the loop is plain
	// rather than paid for up to the output limit. Thinking is watched too:
	// it loops the same way, unseen.
	var textLoop, thinkLoop loopDetector
	var thinking strings.Builder // kept only to bill an abandoned reply
	looped := false

	// Preserve visible text and usage for chargeCutOff, but never expose
	// a failed generation's tool calls. Unseen retryable attempts are
	// still discarded by ChatStream before retrying.
	failed := func(ae *APIError) (*Response, bool, error) {
		ae.Model = model
		if ae.Retryable() {
			c.markBadProvider(provider)
		}
		if !emitted && usage.EffectiveTotal() == 0 && usage.Cost == 0 {
			return nil, emitted, ae
		}
		return &Response{
			Message: Message{Role: "assistant", Content: content.String()},
			Usage:   usage, Model: model, Provider: provider,
		}, emitted, ae
	}

	done, malformed := false, false
	var chunk streamChunk
	sc := bufio.NewScanner(stream)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		// Decode before the next Scan reuses its buffer. Unmarshal owns
		// the decoded strings and copies retained RawMessage fields.
		payload, ok := bytes.CutPrefix(sc.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		payload = bytes.TrimSpace(payload)
		if len(payload) == 0 {
			continue
		}
		if bytes.Equal(payload, []byte("[DONE]")) {
			done = true
			break
		}
		// Reuse the choice storage within this stream. Unmarshal leaves
		// omitted fields untouched, so reset both the elements and header.
		clear(chunk.Choices)
		chunk = streamChunk{Choices: chunk.Choices[:0]}
		if json.Unmarshal(payload, &chunk) != nil {
			// Dropping even one delta can leave valid but wrong tool arguments.
			malformed = true
			break
		}
		// Capture model from first chunk that carries it (OpenRouter may route differently)
		if chunk.Model != "" && model == opt.Model {
			model = chunk.Model
		}
		if chunk.Usage != nil {
			usage = *chunk.Usage
		}
		if chunk.Provider != "" {
			provider = chunk.Provider
		}
		if chunk.Error != nil {
			return failed(classifyEmbedded(rawErrCode(chunk.Error.Code), chunk.Error.Message))
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		ch := chunk.Choices[0]
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			finish = *ch.FinishReason
		}
		if ch.NativeFinish != nil && *ch.NativeFinish != "" {
			native = *ch.NativeFinish
		}
		if ae := choiceError(finish, ch.Error); ae != nil {
			return failed(ae)
		}
		// Only actual model output extends the idle timer. TCP packet
		// boundaries, SSE comments and empty heartbeat deltas are irrelevant.
		d := ch.Delta
		if d.Content != "" || d.Reasoning != "" || len(d.ReasoningDetails) > 0 || len(d.ToolCalls) > 0 || (ch.FinishReason != nil && *ch.FinishReason != "") {
			watch.progress()
		}
		if ch.Delta.Content != "" {
			content.WriteString(ch.Delta.Content)
			if onText != nil {
				onText(ch.Delta.Content)
				emitted = true
			}
			if opt.DetectLoops && textLoop.feed(ch.Delta.Content) {
				looped = true
				break
			}
		}
		if opt.DetectLoops && ch.Delta.Reasoning != "" {
			thinking.WriteString(ch.Delta.Reasoning)
			if thinkLoop.feed(ch.Delta.Reasoning) {
				looped = true
				break
			}
		}
		if captureReasoning {
			if ch.Delta.Reasoning != "" {
				rAcc.addText(ch.Delta.Reasoning)
			}
			for _, rd := range ch.Delta.ReasoningDetails {
				rAcc.add(rd)
			}
		}
		for _, tc := range ch.Delta.ToolCalls {
			acc, ok := toolAcc[tc.Index]
			// Never splice one call's arguments into a different tool.
			// Repeated metadata is fine, but an index has one identity.
			if tc.Index < 0 || (ok && (conflicts(acc.ID, tc.ID) ||
				conflicts(acc.Type, tc.Type) || conflicts(acc.Function.Name, tc.Function.Name))) {
				return failed(&APIError{Kind: ErrServer, Status: http.StatusOK, Body: "invalid tool call index or conflicting stream metadata"})
			}
			if !ok {
				acc = &partialCall{}
				toolAcc[tc.Index] = acc
			}
			if tc.ID != "" {
				acc.ID = tc.ID
			}
			if tc.Type != "" {
				acc.Type = tc.Type
			}
			if tc.Function.Name != "" {
				acc.Function.Name = tc.Function.Name
			}
			acc.args.WriteString(tc.Function.Arguments)
		}
	}
	if looped {
		return &Response{Message: Message{Role: "assistant", Content: content.String(), Reasoning: thinking.String()},
			FinishReason: FinishRepetition, Model: model}, emitted, nil
	}
	indices := make([]int, 0, len(toolAcc))
	for idx := range toolAcc {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	var toolCalls []ToolCall
	for _, idx := range indices {
		acc := toolAcc[idx]
		if acc.Type == "" {
			acc.Type = "function"
		}
		acc.Function.Arguments = acc.args.String()
		toolCalls = append(toolCalls, acc.ToolCall)
	}

	resp2 := &Response{
		Message:      Message{Role: "assistant", Content: content.String(), ToolCalls: toolCalls},
		FinishReason: normalizeFinish(finish, native),
		Usage:        usage,
		Model:        model,
		Provider:     provider,
	}
	if captureReasoning {
		rAcc.apply(&resp2.Message)
	}

	// On a mid-stream read error, return what was assembled so far alongside the
	// error rather than discarding it — the caller can salvage the partial content.
	if err := sc.Err(); err != nil {
		return resp2, emitted, fmt.Errorf("%s: stream read (partial returned): %w", model, err)
	}
	if malformed {
		c.markBadProvider(provider)
		return resp2, emitted, &APIError{Kind: ErrServer, Status: http.StatusOK, Model: model,
			Body: "malformed stream event"}
	}
	// A clean HTTP EOF can still cut off a generation between valid SSE
	// events. Never let an incomplete tool batch reach the dispatcher.
	// Some upstreams send only a finish reason, others only [DONE].
	if !done && finish == "" && native == "" {
		c.markBadProvider(provider)
		return resp2, emitted, &APIError{Kind: ErrServer, Status: http.StatusOK, Model: model,
			Body: "stream ended before a finish reason or [DONE]"}
	}
	return resp2, emitted, nil
}

// dumpDir is OPEN_AGENT_DUMP_REQUESTS: when set to a directory, every request
// body and the raw response (the SSE stream verbatim for streaming calls) are
// written there as NNNN.req.json / NNNN.res.txt. Diagnostic only — it is the
// one way to see what a provider actually streamed when an assembled tool call
// comes back malformed. The API key is in the header, never in the body.
func dumpDir() string { return os.Getenv("OPEN_AGENT_DUMP_REQUESTS") }

var dumpSeq atomic.Int64

func dumpExchange(reqBody, res []byte) {
	dir := dumpDir()
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	n := dumpSeq.Add(1)
	base := filepath.Join(dir, fmt.Sprintf("%04d", n))
	_ = os.WriteFile(base+".req.json", reqBody, 0o644)
	_ = os.WriteFile(base+".res.txt", res, 0o644)
}

// retryAfter extracts a server-advised wait from a rate-limit error, else 0.
func retryAfter(err error) time.Duration {
	if ae, ok := err.(*APIError); ok {
		return ae.RetryAfter
	}
	return 0
}

// maxBackoff caps any single wait so a hostile/buggy Retry-After can't stall a run.
const maxBackoff = 45 * time.Second

// backoff waits before the next attempt: the server's Retry-After if given,
// otherwise exponential (1,2,4s) with full jitter, capped at maxBackoff. Returns
// false if ctx is cancelled.
func backoff(ctx context.Context, attempt int, after time.Duration) bool {
	var d time.Duration
	if after > 0 {
		d = after
	} else {
		base := time.Duration(int64(time.Second) << uint(attempt)) // 1s,2s,4s
		d = base/2 + time.Duration(rand.Int63n(int64(base/2)+1))
	}
	if d > maxBackoff {
		d = maxBackoff
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
