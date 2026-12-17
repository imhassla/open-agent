package llm

import (
	"context"
	"fmt"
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

func (w *stallWatch) progress() {
	if w != nil && !w.stalled.Load() {
		w.waited.Store(int64(stallIdle))
		w.timer.Reset(stallIdle)
	}
}

// explain turns the canceled attempt's error into the stall it was.
func (w *stallWatch) explain(err error) error {
	if !w.stalled.Load() {
		return err
	}
	return &APIError{Kind: ErrServer, Body: fmt.Sprintf("provider sent no data for %s (stalled): %v", time.Duration(w.waited.Load()), err)}
}
