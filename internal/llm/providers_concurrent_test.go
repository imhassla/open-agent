package llm

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type endpointTransport func(*http.Request) (*http.Response, error)

func (f endpointTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheapOrderConcurrentModels(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := New("", WithPriceRouting())
	started, release := make(chan struct{}), make(chan struct{})
	var hits atomic.Int32
	c.HTTP = &http.Client{Transport: endpointTransport(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/slow/") {
			if hits.Add(1) == 1 {
				close(started)
			}
			<-release
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":{"endpoints":[{"tag":"fast","pricing":{"prompt":"1","completion":"1"}},{"tag":"tools","pricing":{"prompt":"2","completion":"2"},"supported_parameters":["tools"]}]}}`))}, nil
	})}
	c.cheapOrder("test/hot", false)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Go(func() {
			tools := i%2 == 0
			order := c.cheapOrder("test/slow", tools)
			if len(order) == 0 || tools != (order[0].tag == "tools") {
				t.Errorf("bad order %v for %v", order, tools)
			}
		})
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		close(release)
		wg.Wait()
		t.Fatal("no fetch")
	}
	done := make(chan struct{}, 2)
	for _, m := range []string{"test/hot", "test/other"} {
		wg.Go(func() {
			if order := c.cheapOrder(m, false); len(order) == 0 || order[0].tag != "fast" {
				t.Errorf("%s: %v", m, order)
			}
			done <- struct{}{}
		})
	}
waitForOthers:
	for range 2 {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("unrelated lookup blocked")
			break waitForOthers
		}
	}
	close(release)
	wg.Wait()
	if hits.Load() != 1 {
		t.Fatalf("slow model fetched %d times, want 1", hits.Load())
	}
}

func TestCheapOrderFailureBackoff(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := New("", WithPriceRouting())
	requests := 0
	c.HTTP = &http.Client{Transport: endpointTransport(func(*http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: 503, Status: "503", Body: http.NoBody}, nil
	})}
	for _, tools := range []bool{false, true} {
		if order := c.cheapOrder("test/down", tools); order != nil {
			t.Fatal(order)
		}
	}
	if requests != 1 {
		t.Fatalf("got %d requests during backoff, want 1", requests)
	}
	e := c.prices.byKey["test/down"]
	if retry := time.Until(e.at.Add(endpointsTTL)); retry < 9*time.Minute || retry > 10*time.Minute {
		t.Fatalf("retry in %v", retry)
	}
	e.at = time.Now().Add(-endpointsTTL - time.Second)
	c.cheapOrder("test/down", true)
	if requests != 2 {
		t.Fatal("no retry after expiration")
	}
}
