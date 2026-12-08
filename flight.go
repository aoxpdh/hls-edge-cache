package main

import (
	"io"
	"net/http"
	"sync"
)

// fillResult is the outcome of one shared origin fill.
type fillResult struct {
	fillID  string  // request ID the origin saw for this fill
	body    []byte  // complete 200 body, or a small non-200 body shared with every waiter
	status  int     // origin status when the response is shared
	stored  bool    // the body was added to the cache
	cached  bool    // a concurrent fill had already stored the object; no origin request
	failure int     // 502 or 504 when the origin request failed
	message string  // error text sent with failure
	fillMS  float64 // origin request to last body byte, for stored or shared bodies
	// An unstorable 200 (too large or without verifiable length) is streamed to the
	// leader only. Waiters fetch it on their own. The leader must close handoff.
	handoff     *http.Response
	handoffBody io.Reader
}

func (r fillResult) fallback() bool { return r.handoff != nil }

type flight struct {
	done    chan struct{}
	result  fillResult
	waiters int // requests that joined after the leader, guarded by flightGroup.mu
}

// flightGroup collapses concurrent cache misses for the same object into one
// origin request, as a CDN does with collapsed forwarding.
type flightGroup struct {
	mu      sync.Mutex
	flights map[string]*flight
}

func newFlightGroup() *flightGroup {
	return &flightGroup{flights: make(map[string]*flight)}
}

// join returns the in-flight fill for key, starting fill in a new goroutine if
// there is none. The fill runs independently of every caller, so a client that
// disconnects cannot cancel the fill for the others. The key is released only
// after fill returns, so a body is already in the cache before a later miss can
// start another fill.
func (g *flightGroup) join(key string, fill func() fillResult) (*flight, bool) {
	g.mu.Lock()
	if f, ok := g.flights[key]; ok {
		f.waiters++
		g.mu.Unlock()
		return f, false
	}
	f := &flight{done: make(chan struct{})}
	g.flights[key] = f
	g.mu.Unlock()

	go func() {
		f.result = fill()
		g.mu.Lock()
		delete(g.flights, key)
		g.mu.Unlock()
		close(f.done)
	}()
	return f, true
}

// waiting reports how many requests are collapsed into the fill for key.
func (g *flightGroup) waiting(key string) (int, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f, ok := g.flights[key]
	if !ok {
		return 0, false
	}
	return f.waiters, true
}
