package llm

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// How long a stream may go without data before its attempt is cut. The first
// chunk waits for the prompt to be read (a long uncached prompt on a slow
// upstream took ~15 s); later chunks arrive every few tokens. OpenRouter's
// ": OPENROUTER PROCESSING" keepalive comments do not count — an upstream
// that never starts sends them for minutes. A provider that took a large
// agent prompt and sent nothing for 67 s, then dropped it, is what this cuts.
var (
	stallFirstData = 120 * time.Second
	stallIdle      = 60 * time.Second
)

// stallWatch cancels a stream attempt that receives no data in time.
type stallWatch struct {
	timer   *time.Timer
	stalled atomic.Bool
	waited  atomic.Int64 // the timeout that fired, for the error
}

func newStallWatch(cancel context.CancelFunc) *stallWatch {
	w := &stallWatch{}
	w.waited.Store(int64(stallFirstData))
	w.timer = time.AfterFunc(stallFirstData, func() {
		w.stalled.Store(true)
		cancel()
	})
	return w
}

func (w *stallWatch) stop() { w.timer.Stop() }

// reader resets the watch whenever a read carries SSE data.
func (w *stallWatch) reader(r io.Reader) io.Reader { return &stallReader{r: r, w: w} }

// explain turns the canceled attempt's error into the stall it was.
func (w *stallWatch) explain(err error) error {
	if !w.stalled.Load() {
		return err
	}
	return &APIError{Kind: ErrServer, Body: fmt.Sprintf("provider sent no data for %s (stalled): %v", time.Duration(w.waited.Load()), err)}
}

type stallReader struct {
	r io.Reader
	w *stallWatch
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 && bytes.Contains(p[:n], []byte("data:")) && !s.w.stalled.Load() {
		s.w.waited.Store(int64(stallIdle))
		s.w.timer.Reset(stallIdle)
	}
	return n, err
}

// firstProvider names the upstream a request goes to first: the head of its
// cheapest-provider order ("" without one).
func (c *Client) firstProvider(opt ChatOptions) string {
	if m := os.Getenv("OPEN_AGENT_PROVIDER_MODE"); m != "" && m != "cheap" {
		return ""
	}
	ign := c.ignoredProviders()
	for _, t := range c.cheapOrder(opt.Model, len(opt.Tools) > 0) {
		if !ignoredTag(ign, t) {
			slug, _, _ := strings.Cut(t, "/")
			return slug
		}
	}
	return ""
}
