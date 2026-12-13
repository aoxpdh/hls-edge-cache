package main

// Trace-driven comparison of cache policies. The LRU variants call the edge's
// own byteCache and startupSegment routing, so their hits and evictions are the
// ones the server would make for the same request sequence. The aging LFU is a
// simulation-only control.

import (
	"container/heap"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"sort"
	"strings"
)

// Object sizes measured on the two encoded clips (720p, 2 s fMP4 segments).
var (
	measuredPlaylist = 1187
	measuredInit     = 1420
	measuredSegments = []int{
		572116, 855075, 772923, 758071, 858011, 600954, 345504, 456433, 698761, 709202,
		951923, 884448, 578285, 743464, 932620, 850876, 1014676, 859534, 660565, 426839,
		476809, 502722, 802606, 710028, 531513, 807259, 589469, 832130, 859277, 852155,
		764355, 804065, 776039, 521865, 926026, 920365, 767414, 670435, 840725, 635731,
		616308, 841830, 477459, 788296, 703975, 892046, 758326, 790495, 511662, 589366,
		655289, 705395, 962939, 1099062, 615408, 797757, 604735, 493378, 548185, 754786,
	}
)

const segmentsPerClip = 30

type simRequest struct {
	at      float64
	session int
	path    string
	size    int
	kind    string // playlist, init, seg0, seg1, segment
}

type simWorkload struct {
	requests []simRequest
	sessions int
}

// simPolicy answers one request and admits the object on a miss.
type simPolicy interface {
	request(path string, size int) bool
}

// edgePolicy reuses the server's caches: one byteCache for plain LRU, or the
// startup pool plus the main pool as newEdge builds them.
type edgePolicy struct {
	main, startup *byteCache
	protectInit   bool
	zero          []byte
}

func newEdgePolicy(capacity, startupCapacity int, protectInit bool) *edgePolicy {
	p := &edgePolicy{main: newByteCache(capacity - startupCapacity), protectInit: protectInit, zero: make([]byte, 1<<21)}
	if startupCapacity > 0 {
		p.startup = newByteCache(startupCapacity)
	}
	return p
}

func (p *edgePolicy) cacheFor(path string) *byteCache {
	if p.startup == nil {
		return p.main
	}
	if startupSegment.MatchString(path) {
		return p.startup
	}
	if p.protectInit && (strings.HasSuffix(path, "/init.mp4") || strings.HasSuffix(path, ".m3u8")) {
		return p.startup
	}
	return p.main
}

func (p *edgePolicy) request(path string, size int) bool {
	cache := p.cacheFor(path)
	if _, ok := cache.get(path); ok {
		return true
	}
	cache.add(path, p.zero[:size])
	return false
}

// lfuPolicy evicts the least frequently used object; counts are halved every
// agingPeriod requests so that old popularity fades.
type lfuPolicy struct {
	capacity, used, tick, agingPeriod int
	items                             map[string]*lfuItem
}

type lfuItem struct {
	path       string
	size, freq int
	last       int
}

func newLFUPolicy(capacity, agingPeriod int) *lfuPolicy {
	return &lfuPolicy{capacity: capacity, agingPeriod: agingPeriod, items: make(map[string]*lfuItem)}
}

func (p *lfuPolicy) request(path string, size int) bool {
	p.tick++
	if p.agingPeriod > 0 && p.tick%p.agingPeriod == 0 {
		for _, it := range p.items {
			it.freq /= 2
		}
	}
	if it, ok := p.items[path]; ok {
		it.freq++
		it.last = p.tick
		return true
	}
	if size > p.capacity {
		return false
	}
	for p.used+size > p.capacity {
		var victim *lfuItem
		for _, it := range p.items {
			if victim == nil || it.freq < victim.freq || (it.freq == victim.freq && it.last < victim.last) {
				victim = it
			}
		}
		delete(p.items, victim.path)
		p.used -= victim.size
	}
	p.items[path] = &lfuItem{path: path, size: size, freq: 1, last: p.tick}
	p.used += size
	return false
}

// eventQueue merges the per-session request streams in time order.
type eventQueue []simRequest

func (q eventQueue) Len() int            { return len(q) }
func (q eventQueue) Less(i, j int) bool  { return q[i].at < q[j].at }
func (q eventQueue) Swap(i, j int)       { q[i], q[j] = q[j], q[i] }
func (q *eventQueue) Push(x interface{}) { *q = append(*q, x.(simRequest)) }
func (q *eventQueue) Pop() interface{} {
	old := *q
	item := old[len(old)-1]
	*q = old[:len(old)-1]
	return item
}

// buildWorkload draws clips by Zipf popularity, reshuffles the ranking halfway
// through, and gives each session a viewing length with many early exits.
func buildWorkload(seed int64, clips, sessions int, zipfS, arrivalPerSecond float64) simWorkload {
	rng := rand.New(rand.NewSource(seed))
	sizes := make([][]int, clips)
	for c := range sizes {
		sizes[c] = make([]int, segmentsPerClip)
		for s := range sizes[c] {
			sizes[c][s] = measuredSegments[rng.Intn(len(measuredSegments))]
		}
	}
	weights := make([]float64, clips)
	total := 0.0
	for r := range weights {
		weights[r] = 1 / math.Pow(float64(r+1), zipfS)
		total += weights[r]
	}
	rankToClip := rng.Perm(clips)
	pick := func() int {
		x := rng.Float64() * total
		for r, w := range weights {
			if x < w {
				return rankToClip[r]
			}
			x -= w
		}
		return rankToClip[clips-1]
	}
	length := func() int {
		switch u := rng.Float64(); {
		case u < 0.25:
			return 1 + rng.Intn(3) // early exit
		case u < 0.70:
			k := 1 + int(rng.ExpFloat64()*8)
			if k > segmentsPerClip {
				k = segmentsPerClip
			}
			return k
		default:
			return segmentsPerClip // watches to the end
		}
	}

	q := &eventQueue{}
	t := 0.0
	for s := 0; s < sessions; s++ {
		if s == sessions/2 {
			rankToClip = rng.Perm(clips) // popularity shift
		}
		t += rng.ExpFloat64() / arrivalPerSecond
		clip := pick()
		base := fmt.Sprintf("/media/c%03d/v1/720p/", clip)
		heap.Push(q, simRequest{at: t, session: s, path: base + "index.m3u8", size: measuredPlaylist, kind: "playlist"})
		heap.Push(q, simRequest{at: t + 0.001, session: s, path: base + "init.mp4", size: measuredInit, kind: "init"})
		watched := length()
		for k := 0; k < watched; k++ {
			kind := "segment"
			if k == 0 {
				kind = "seg0"
			} else if k == 1 {
				kind = "seg1"
			}
			at := t + 0.002
			if k > 1 {
				at = t + float64(k-1)*2 // one segment ahead of playback
			}
			heap.Push(q, simRequest{at: at, session: s, path: fmt.Sprintf("%ssegment-%03d.m4s", base, k), size: sizes[clip][k], kind: kind})
		}
	}
	out := make([]simRequest, 0, q.Len())
	for q.Len() > 0 {
		out = append(out, heap.Pop(q).(simRequest))
	}
	return simWorkload{requests: out, sessions: sessions}
}

type simResult struct {
	Policy             string  `json:"policy"`
	CapacityMiB        int     `json:"capacity_mib"`
	ZipfS              float64 `json:"zipf_s"`
	Seed               int64   `json:"seed"`
	StartupHitRatio    float64 `json:"startup_object_hit_ratio"`
	SessionsAllStartup float64 `json:"sessions_startup_all_hit"`
	ByteHitRatio       float64 `json:"byte_hit_ratio"`
	OriginMBPerSession float64 `json:"origin_mb_per_session"`
	DelayMeanMs        float64 `json:"model_startup_delay_mean_ms"`
	DelayP95Ms         float64 `json:"model_startup_delay_p95_ms"`
	DelayOver500       float64 `json:"model_startup_delay_over_500ms"`
}

// Miss costs from the TCP experiment at 80 ms RTT on a reused edge-origin
// connection: a small object costs one round trip, a first segment the
// measured median of 577 ms. hls.js fetches init and segment 0 in parallel.
const (
	smallMissMs    = 80.0
	segment0MissMs = 577.0
)

func evaluate(policy simPolicy, w simWorkload, warmupSessions int) (startupHit, sessionsAllHit, byteHit, originMBPerSession, mean, p95, over500 float64) {
	type sessionMiss struct{ playlist, init, seg0 bool }
	misses := make(map[int]*sessionMiss)
	var startupReq, startupHits int
	var bytes, hitBytes, originBytes int64
	for _, r := range w.requests {
		hit := policy.request(r.path, r.size)
		if r.session < warmupSessions {
			continue
		}
		sm := misses[r.session]
		if sm == nil {
			sm = &sessionMiss{}
			misses[r.session] = sm
		}
		bytes += int64(r.size)
		if hit {
			hitBytes += int64(r.size)
		} else {
			originBytes += int64(r.size)
		}
		if r.kind != "segment" {
			startupReq++
			if hit {
				startupHits++
			}
		}
		switch r.kind {
		case "playlist":
			sm.playlist = !hit
		case "init":
			sm.init = !hit
		case "seg0":
			sm.seg0 = !hit
		}
	}
	delays := make([]float64, 0, len(misses))
	allHit := 0
	for _, sm := range misses {
		d := 0.0
		if sm.playlist {
			d += smallMissMs
		}
		parallel := 0.0
		if sm.init {
			parallel = smallMissMs
		}
		if sm.seg0 && segment0MissMs > parallel {
			parallel = segment0MissMs
		}
		d += parallel
		if d == 0 {
			allHit++
		}
		delays = append(delays, d)
	}
	sort.Float64s(delays)
	n := float64(len(delays))
	sum, over := 0.0, 0
	for _, d := range delays {
		sum += d
		if d > 500 {
			over++
		}
	}
	return float64(startupHits) / float64(startupReq), float64(allHit) / n, float64(hitBytes) / float64(bytes),
		float64(originBytes) / 1e6 / n, sum / n, delays[int(math.Ceil(0.95*n))-1], float64(over) / n
}

func runSimulation(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("simulate", flag.ContinueOnError)
	seeds := fs.Int("seeds", 30, "seeds per configuration")
	clips := fs.Int("clips", 100, "catalog size")
	sessions := fs.Int("sessions", 4000, "sessions per seed")
	rate := fs.Float64("rate", 2, "session arrivals per second")
	capacities := fs.String("capacities", "16,32,64", "cache sizes in MiB")
	zipfs := fs.String("zipf", "1.0", "Zipf exponents")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var results []simResult
	for _, z := range splitFloats(*zipfs) {
		for _, capMiB := range splitInts(*capacities) {
			for seed := int64(1); seed <= int64(*seeds); seed++ {
				w := buildWorkload(seed, *clips, *sessions, z, *rate)
				capacity := capMiB << 20
				policies := []struct {
					name string
					p    simPolicy
				}{
					{"lru", newEdgePolicy(capacity, 0, false)},
					{"startup-reserved", newEdgePolicy(capacity, capacity/4, false)},
					{"startup+init-reserved", newEdgePolicy(capacity, capacity/4, true)},
					{"aging-lfu", newLFUPolicy(capacity, 2000)},
				}
				for _, pol := range policies {
					r := simResult{Policy: pol.name, CapacityMiB: capMiB, ZipfS: z, Seed: seed}
					r.StartupHitRatio, r.SessionsAllStartup, r.ByteHitRatio, r.OriginMBPerSession,
						r.DelayMeanMs, r.DelayP95Ms, r.DelayOver500 = evaluate(pol.p, w, *sessions/5)
					results = append(results, r)
				}
			}
		}
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", " ")
	if err := enc.Encode(results); err != nil {
		return 1
	}
	return 0
}

func splitInts(s string) []int {
	var out []int
	for _, f := range splitFloats(s) {
		out = append(out, int(f))
	}
	return out
}

func splitFloats(s string) []float64 {
	var out []float64
	for _, part := range strings.Split(s, ",") {
		var v float64
		if _, err := fmt.Sscan(strings.TrimSpace(part), &v); err == nil {
			out = append(out, v)
		}
	}
	return out
}
