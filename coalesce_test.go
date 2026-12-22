package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gatedOrigin blocks every origin request until release is closed and counts calls.
type gatedOrigin struct {
	calls   atomic.Int32
	release chan struct{}
	reply   func(call int32, r *http.Request) (*http.Response, error)
}

func newGatedOrigin(reply func(call int32, r *http.Request) (*http.Response, error)) *gatedOrigin {
	return &gatedOrigin{release: make(chan struct{}), reply: reply}
}

func (o *gatedOrigin) RoundTrip(r *http.Request) (*http.Response, error) {
	call := o.calls.Add(1)
	select {
	case <-o.release:
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	return o.reply(call, r)
}

func gatedEdge(t *testing.T, origin *gatedOrigin, output io.Writer) *edge {
	t.Helper()
	u, err := parseOrigin("http://origin:8080")
	if err != nil {
		t.Fatal(err)
	}
	return newEdge(u, origin, ".", cacheCapacity, 0, output)
}

// waitForWaiters blocks until n requests have joined the in-flight fill for p.
func waitForWaiters(t *testing.T, e *edge, p string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got, ok := e.fills.waiting(p); ok && got >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	got, _ := e.fills.waiting(p)
	t.Fatalf("waiters = %d, want %d", got, n)
}

type result struct {
	code        int
	body        string
	cacheStatus string
}

// startGets issues n concurrent GETs; contexts may be nil for background requests.
func startGets(e *edge, p string, contexts []context.Context) (*sync.WaitGroup, []result) {
	var wg sync.WaitGroup
	results := make([]result, len(contexts))
	for i, ctx := range contexts {
		wg.Add(1)
		go func(i int, ctx context.Context) {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodGet, p, nil)
			if ctx != nil {
				r = r.WithContext(ctx)
			}
			w := httptest.NewRecorder()
			e.ServeHTTP(w, r)
			results[i] = result{w.Code, w.Body.String(), w.Header().Get("Cache-Status")}
		}(i, ctx)
	}
	return &wg, results
}

func decodeLogs(t *testing.T, logs *bytes.Buffer) []mediaLog {
	t.Helper()
	var entries []mediaLog
	dec := json.NewDecoder(bytes.NewReader(logs.Bytes()))
	for {
		var entry mediaLog
		if err := dec.Decode(&entry); errors.Is(err, io.EOF) {
			return entries
		} else if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry)
	}
}

func TestConcurrentMissesShareOneOriginRequest(t *testing.T) {
	const n = 50
	body := strings.Repeat("segment-bytes-", 4096)
	var logs safeBuffer
	origin := newGatedOrigin(func(int32, *http.Request) (*http.Response, error) {
		return originResponse(http.StatusOK, body), nil
	})
	e := gatedEdge(t, origin, &logs)

	wg, results := startGets(e, segmentPath, make([]context.Context, n))
	waitForWaiters(t, e, segmentPath, n-1)
	close(origin.release)
	wg.Wait()

	if got := origin.calls.Load(); got != 1 {
		t.Fatalf("origin calls = %d, want 1", got)
	}
	stored, collapsed := 0, 0
	for _, r := range results {
		if r.code != http.StatusOK || r.body != body {
			t.Fatalf("status %d, body length %d", r.code, len(r.body))
		}
		switch r.cacheStatus {
		case "edge; fwd=uri-miss; stored":
			stored++
		case "edge; fwd=uri-miss; collapsed":
			collapsed++
		default:
			t.Fatalf("Cache-Status = %q", r.cacheStatus)
		}
	}
	if stored != 1 || collapsed != n-1 {
		t.Fatalf("stored = %d, collapsed = %d", stored, collapsed)
	}
	entries := decodeLogs(t, &logs.Buffer)
	fill := ""
	for _, entry := range entries {
		if entry.Result == "MISS" {
			fill = entry.RequestID
		}
	}
	for _, entry := range entries {
		if entry.FillID != fill || fill == "" {
			t.Fatalf("log %+v does not point at fill %q", entry, fill)
		}
	}
	// The object is now cached for everyone.
	checkResponse(t, request(t, e, http.MethodGet, segmentPath, nil), 200, body, "edge; hit")
}

func TestCollapseOffSendsEveryMissToOrigin(t *testing.T) {
	origin := newGatedOrigin(func(int32, *http.Request) (*http.Response, error) {
		return originResponse(http.StatusOK, "segment"), nil
	})
	e := gatedEdge(t, origin, io.Discard)
	e.noCollapse = true
	wg, results := startGets(e, segmentPath, make([]context.Context, 5))
	deadline := time.Now().Add(5 * time.Second)
	for origin.calls.Load() < 5 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(origin.release)
	wg.Wait()
	for _, r := range results {
		if r.code != http.StatusOK || r.body != "segment" {
			t.Fatalf("got %+v", r)
		}
	}
	if got := origin.calls.Load(); got != 5 {
		t.Fatalf("origin calls = %d, want 5 without collapsing", got)
	}
}

func TestLeaderCancelDoesNotFailWaiters(t *testing.T) {
	body := "complete segment"
	var logs safeBuffer
	origin := newGatedOrigin(func(int32, *http.Request) (*http.Response, error) {
		return originResponse(http.StatusOK, body), nil
	})
	e := gatedEdge(t, origin, &logs)

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone, _ := startGets(e, segmentPath, []context.Context{leaderCtx})
	waitForFill(t, e, segmentPath)
	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiters, results := startGets(e, segmentPath, []context.Context{nil, nil, waiterCtx})
	waitForWaiters(t, e, segmentPath, 3)

	cancelLeader()
	cancelWaiter()
	time.Sleep(20 * time.Millisecond) // the cancelled waiter returns before the fill ends
	close(origin.release)
	leaderDone.Wait()
	waiters.Wait()

	for _, r := range results[:2] {
		if r.code != http.StatusOK || r.body != body || r.cacheStatus != "edge; fwd=uri-miss; collapsed" {
			t.Fatalf("waiter got %+v", r)
		}
	}
	if origin.calls.Load() != 1 {
		t.Fatalf("origin calls = %d", origin.calls.Load())
	}
	checkResponse(t, request(t, e, http.MethodGet, segmentPath, nil), 200, body, "edge; hit")

	closed := 0
	for _, entry := range decodeLogs(t, &logs.Buffer) {
		if entry.Status == statusClientClosed {
			closed++
			if entry.Bytes != 0 {
				t.Fatalf("a closed client was sent %d bytes", entry.Bytes)
			}
		}
		if entry.Status == http.StatusBadGateway {
			t.Fatalf("client cancellation logged as 502: %+v", entry)
		}
	}
	if closed != 2 {
		t.Fatalf("499 entries = %d, want 2 (leader and one waiter)", closed)
	}
}

func TestAllClientsLeaveFillStillStores(t *testing.T) {
	body := "segment"
	var logs safeBuffer
	origin := newGatedOrigin(func(int32, *http.Request) (*http.Response, error) {
		return originResponse(http.StatusOK, body), nil
	})
	e := gatedEdge(t, origin, &logs)
	ctx, cancel := context.WithCancel(context.Background())
	wg, _ := startGets(e, segmentPath, []context.Context{ctx, ctx, ctx})
	waitForWaiters(t, e, segmentPath, 2)
	cancel()
	close(origin.release)
	wg.Wait()
	checkResponse(t, request(t, e, http.MethodGet, segmentPath, nil), 200, body, "edge; hit")
	if origin.calls.Load() != 1 {
		t.Fatalf("origin calls = %d", origin.calls.Load())
	}
}

func TestOriginFailuresAreSharedAndRetried(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reply   func(int32, *http.Request) (*http.Response, error)
		status  int
		message string
	}{
		{"network error", func(int32, *http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		}, http.StatusBadGateway, "origin request failed\n"},
		{"truncated body", func(int32, *http.Request) (*http.Response, error) {
			r := originResponse(http.StatusOK, "short")
			r.ContentLength = 100
			return r, nil
		}, http.StatusBadGateway, "incomplete origin response\n"},
		{"not found", func(int32, *http.Request) (*http.Response, error) {
			return originResponse(http.StatusNotFound, "no such segment"), nil
		}, http.StatusNotFound, "no such segment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := newGatedOrigin(tc.reply)
			e := gatedEdge(t, origin, io.Discard)
			wg, results := startGets(e, segmentPath, make([]context.Context, 5))
			waitForWaiters(t, e, segmentPath, 4)
			close(origin.release)
			wg.Wait()
			for _, r := range results {
				if r.code != tc.status || r.body != tc.message {
					t.Fatalf("got %d %q, want %d %q", r.code, r.body, tc.status, tc.message)
				}
			}
			if origin.calls.Load() != 1 {
				t.Fatalf("origin calls = %d, want 1 shared request", origin.calls.Load())
			}
			// Nothing was cached, so the next miss asks the origin again.
			request(t, e, http.MethodGet, segmentPath, nil)
			if origin.calls.Load() != 2 {
				t.Fatalf("origin calls after retry = %d, want 2", origin.calls.Load())
			}
		})
	}
}

func TestOriginTimeoutIsGatewayTimeout(t *testing.T) {
	origin := newGatedOrigin(nil) // never released
	e := gatedEdge(t, origin, io.Discard)
	e.originTimeout = 30 * time.Millisecond
	wg, results := startGets(e, segmentPath, make([]context.Context, 3))
	wg.Wait()
	for _, r := range results {
		if r.code != http.StatusGatewayTimeout {
			t.Fatalf("got %d %q, want 504", r.code, r.body)
		}
	}
}

func TestUnstorableObjectStreamsToLeaderOnly(t *testing.T) {
	large := strings.Repeat("x", 64)
	origin := newGatedOrigin(func(int32, *http.Request) (*http.Response, error) {
		return originResponse(http.StatusOK, large), nil
	})
	u, _ := parseOrigin("http://origin:8080")
	e := newEdge(u, origin, ".", 32, 0, io.Discard)
	wg, results := startGets(e, segmentPath, make([]context.Context, 3))
	waitForWaiters(t, e, segmentPath, 2)
	close(origin.release)
	wg.Wait()
	leaders, own := 0, 0
	for _, r := range results {
		if r.code != http.StatusOK || r.body != large {
			t.Fatalf("got %+v", r)
		}
		switch r.cacheStatus {
		case "edge; fwd=uri-miss":
			leaders++
		case "edge; fwd=uri-miss; detail=uncacheable":
			own++
		default:
			t.Fatalf("Cache-Status = %q", r.cacheStatus)
		}
	}
	if leaders != 1 || own != 2 || origin.calls.Load() != 3 {
		t.Fatalf("leaders %d, own fetches %d, origin calls %d", leaders, own, origin.calls.Load())
	}
	if _, ok := e.cache.get(segmentPath); ok {
		t.Fatal("an over-capacity object was cached")
	}
}

func TestRangeAndBypassNeverJoinAFill(t *testing.T) {
	origin := newGatedOrigin(func(_ int32, r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") != "" {
			resp := originResponse(http.StatusPartialContent, "seg")
			resp.Header.Set("Content-Range", "bytes 0-2/7")
			return resp, nil
		}
		return originResponse(http.StatusOK, "segment"), nil
	})
	e := gatedEdge(t, origin, io.Discard)
	wg, _ := startGets(e, segmentPath, []context.Context{nil})
	waitForFill(t, e, segmentPath)

	var side sync.WaitGroup
	side.Add(2)
	var ranged, bypass *httptest.ResponseRecorder
	go func() {
		defer side.Done()
		ranged = request(t, e, http.MethodGet, segmentPath, map[string]string{"Range": "bytes=0-2"})
	}()
	go func() {
		defer side.Done()
		bypass = request(t, e, http.MethodGet, segmentPath, map[string]string{"X-Cache-Mode": "bypass"})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for origin.calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n, _ := e.fills.waiting(segmentPath); n != 0 {
		t.Fatalf("%d range or bypass requests joined the fill", n)
	}
	close(origin.release)
	wg.Wait()
	side.Wait()
	if ranged.Code != http.StatusPartialContent || bypass.Code != http.StatusOK || origin.calls.Load() != 3 {
		t.Fatalf("range %d, bypass %d, origin calls %d", ranged.Code, bypass.Code, origin.calls.Load())
	}
}

func TestClientCancelOnRelayIsNotBadGateway(t *testing.T) {
	var logs safeBuffer
	origin := newGatedOrigin(func(int32, *http.Request) (*http.Response, error) {
		return originResponse(http.StatusOK, "segment"), nil
	})
	e := gatedEdge(t, origin, &logs)
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodGet, segmentPath, nil).WithContext(ctx)
	r.Header.Set("X-Cache-Mode", "bypass")
	done := make(chan struct{})
	go func() {
		e.ServeHTTP(httptest.NewRecorder(), r)
		close(done)
	}()
	for origin.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	entries := decodeLogs(t, &logs.Buffer)
	if len(entries) != 1 || entries[0].Status != statusClientClosed {
		t.Fatalf("logs = %+v, want one 499", entries)
	}
}

func waitForFill(t *testing.T, e *edge, p string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := e.fills.waiting(p); ok {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no fill started")
}

// safeBuffer lets concurrent handlers write log lines.
type safeBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}
