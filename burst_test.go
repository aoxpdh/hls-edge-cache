package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func burstEdge(t *testing.T, calls *atomic.Int32) *edge {
	t.Helper()
	bursts = burstGate{} // each test starts with a fresh rate limit
	u, err := parseOrigin("http://origin:8080")
	if err != nil {
		t.Fatal(err)
	}
	origin := originFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		time.Sleep(20 * time.Millisecond) // long enough for every viewer to miss together
		return originResponse(http.StatusOK, "segment-020"), nil
	})
	return newEdge(u, origin, ".", cacheCapacity, startupCacheCapacity, io.Discard)
}

func runBurst(t *testing.T, e *edge, query string) (*httptest.ResponseRecorder, burstResult) {
	t.Helper()
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/demo/burst?"+query, nil))
	var out burstResult
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return w, out
}

func TestBurstShowsCollapsedForwarding(t *testing.T) {
	for _, tc := range []struct {
		query     string
		origin    int32
		collapsed int
	}{
		{"viewers=8", 1, 7},
		{"viewers=8&collapse=off", 8, 0},
	} {
		var calls atomic.Int32
		e := burstEdge(t, &calls)
		// A cached copy must not hide the burst: the endpoint evicts it first.
		request(t, e, http.MethodGet, burstObject, nil)
		calls.Store(0)

		w, out := runBurst(t, e, tc.query)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d %q", tc.query, w.Code, w.Body.String())
		}
		if calls.Load() != tc.origin || int32(out.OriginRequests) != tc.origin || out.Collapsed != tc.collapsed || out.Failed != 0 {
			t.Fatalf("%s: origin calls %d, result %+v", tc.query, calls.Load(), out)
		}
		if out.Viewers != 8 || len(out.Results) != 8 || out.SlowestMs < out.MedianMs {
			t.Fatalf("%s: result %+v", tc.query, out)
		}
	}
}

func TestBurstIsRateLimitedAndValidated(t *testing.T) {
	var calls atomic.Int32
	e := burstEdge(t, &calls)
	if w, _ := runBurst(t, e, "viewers=13"); w.Code != http.StatusBadRequest {
		t.Fatalf("13 viewers: %d", w.Code)
	}
	if w, _ := runBurst(t, e, "viewers=2"); w.Code != http.StatusOK {
		t.Fatalf("first burst: %d", w.Code)
	}
	w, _ := runBurst(t, e, "viewers=2")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("second burst: %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	w = httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/demo/burst?viewers=2", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", w.Code)
	}
}

func TestClientCannotDisableCollapsing(t *testing.T) {
	var calls atomic.Int32
	e := burstEdge(t, &calls)
	// Only the internal context flag turns collapsing off; headers and queries do not.
	headers := map[string]string{"X-Collapse": "off", "X-Cache-Mode": "fill"}
	done := make(chan struct{})
	for i := 0; i < 4; i++ {
		go func() {
			request(t, e, http.MethodGet, burstObject+"?collapse=off", headers)
			done <- struct{}{}
		}()
	}
	for i := 0; i < 4; i++ {
		<-done
	}
	if calls.Load() != 1 {
		t.Fatalf("origin calls = %d, want 1", calls.Load())
	}
}
