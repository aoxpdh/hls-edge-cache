package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// The burst replays a later segment, so it never empties the startup objects
	// that the playback demo relies on.
	burstObject      = demoMediaPath + "segment-020.m4s"
	burstMaxViewers  = 12
	burstMinInterval = 10 * time.Second
)

type noCollapseKey struct{}

// burstGate keeps the public demo from turning into an origin load generator:
// one burst at a time, and at most one every burstMinInterval.
type burstGate struct {
	mu   sync.Mutex
	busy bool
	last time.Time
}

var bursts burstGate

func (g *burstGate) enter(now time.Time) (time.Duration, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy {
		return burstMinInterval, false
	}
	if wait := burstMinInterval - now.Sub(g.last); wait > 0 {
		return wait, false
	}
	g.busy = true
	return 0, true
}

func (g *burstGate) leave(now time.Time) {
	g.mu.Lock()
	g.busy, g.last = false, now
	g.mu.Unlock()
}

type burstViewer struct {
	Status      int     `json:"status"`
	CacheStatus string  `json:"cache_status"`
	Ms          float64 `json:"ms"`
}

type burstResult struct {
	Object         string        `json:"object"`
	Viewers        int           `json:"viewers"`
	Collapse       bool          `json:"collapse"`
	OriginRequests int           `json:"origin_requests"`
	Collapsed      int           `json:"collapsed"`
	MedianMs       float64       `json:"median_ms"`
	SlowestMs      float64       `json:"slowest_ms"`
	Failed         int           `json:"failed"`
	Results        []burstViewer `json:"results"`
}

// burstDemo evicts one segment and lets N simulated viewers request it at the
// same instant, with or without collapsed forwarding, to show the origin load.
func (e *edge) burstDemo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	n, err := strconv.Atoi(r.URL.Query().Get("viewers"))
	if err != nil || n < 1 || n > burstMaxViewers {
		http.Error(w, "viewers must be 1 to 12", http.StatusBadRequest)
		return
	}
	collapse := r.URL.Query().Get("collapse") != "off"
	if wait, ok := bursts.enter(time.Now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds()+0.999)))
		http.Error(w, "another burst ran recently; try again shortly", http.StatusTooManyRequests)
		return
	}
	defer func() { bursts.leave(time.Now()) }()

	var tag [4]byte
	rand.Read(tag[:])
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if !collapse {
		ctx = context.WithValue(ctx, noCollapseKey{}, true)
	}
	e.cacheFor(burstObject).evict(burstObject)

	results := make([]burstViewer, n)
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	for i := range results {
		ready.Add(1)
		done.Add(1)
		go func(i int) {
			defer done.Done()
			request, _ := http.NewRequestWithContext(ctx, http.MethodGet, burstObject, nil)
			request.Header.Set("X-Playback-ID", "burst-"+hex.EncodeToString(tag[:])+"-"+strconv.Itoa(i))
			sink := &warmResponse{header: make(http.Header)}
			ready.Done()
			<-start
			began := time.Now()
			e.serveMedia(sink, request)
			results[i] = burstViewer{
				Status:      sink.status,
				CacheStatus: sink.header.Get("Cache-Status"),
				Ms:          float64(time.Since(began).Microseconds()) / 1000,
			}
		}(i)
	}
	ready.Wait()
	close(start)
	done.Wait()

	out := burstResult{Object: burstObject, Viewers: n, Collapse: collapse, Results: results}
	times := make([]float64, 0, n)
	for _, v := range results {
		switch {
		case v.Status != http.StatusOK:
			out.Failed++
		case strings.Contains(v.CacheStatus, "collapsed"):
			out.Collapsed++
		case strings.Contains(v.CacheStatus, "fwd="):
			out.OriginRequests++
		}
		times = append(times, v.Ms)
	}
	sort.Float64s(times)
	out.MedianMs = (times[(n-1)/2] + times[n/2]) / 2
	out.SlowestMs = times[n-1]
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}
