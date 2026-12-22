package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

var (
	catalogReplayOut      = flag.String("catalog-replay-out", "", "write the full-size HTTP catalog replay to this JSON file")
	catalogReplaySeeds    = flag.Int("catalog-replay-seeds", 5, "number of paired request traces per catalog")
	catalogReplaySessions = flag.Int("catalog-replay-sessions", 144, "viewer sessions per request trace, before warmup exclusion")
)

type replayRun struct {
	CatalogSize       int    `json:"catalog_size"`
	Seed              int64  `json:"seed"`
	Policy            string `json:"policy"`
	ViewerSessions    int    `json:"measured_sessions"`
	FullStartupHits   int    `json:"fully_cached_startups"`
	Requests          int    `json:"requests"`
	OriginRequests    int    `json:"origin_requests"`
	StartupFetches    int    `json:"startup_origin_requests"`
	MetadataFetches   int    `json:"metadata_origin_requests"`
	LaterSegmentHits  int    `json:"later_segment_hits"`
	LaterSegmentReads int    `json:"later_segment_requests"`
	EdgeBytes         int64  `json:"edge_response_bytes"`
	OriginBytes       int64  `json:"origin_response_bytes"`
}

type replayReport struct {
	Go             string      `json:"go"`
	CacheBytes     int         `json:"cache_bytes"`
	ReservedBytes  int         `json:"reserved_bytes"`
	Zipf           float64     `json:"zipf_exponent"`
	SessionsPerRun int         `json:"sessions_per_run"`
	WarmupSessions int         `json:"warmup_sessions"`
	Runs           []replayRun `json:"runs"`
}

func TestCatalogReplay(t *testing.T) {
	if *catalogReplayOut == "" {
		t.Skip("set -catalog-replay-out to run the full-size HTTP workload")
	}
	if *catalogReplaySeeds < 1 || *catalogReplaySessions < 20 {
		t.Fatal("catalog replay requires at least one seed and 20 viewer sessions")
	}

	const zipf = 1.0
	report := replayReport{
		Go: runtime.Version(), CacheBytes: cacheCapacity, ReservedBytes: startupCacheCapacity,
		Zipf: zipf, SessionsPerRun: *catalogReplaySessions, WarmupSessions: *catalogReplaySessions / 5,
	}
	for _, catalogSize := range []int{12, 48} {
		for seed := int64(1); seed <= int64(*catalogReplaySeeds); seed++ {
			workload := buildWorkload(seed, catalogSize, report.SessionsPerRun, zipf, 2)
			for _, policy := range []string{"lru", "startup-reserved", "startup+init-reserved"} {
				name := fmt.Sprintf("catalog%d/seed%d/%s", catalogSize, seed, policy)
				t.Run(name, func(t *testing.T) {
					result := replayCatalog(t, catalogSize, seed, policy, workload, report.WarmupSessions)
					report.Runs = append(report.Runs, result)
					t.Logf("measured %d requests; fully cached starts %d/%d; origin requests %d; origin bytes %d",
						result.Requests, result.FullStartupHits, result.ViewerSessions, result.OriginRequests, result.OriginBytes)
				})
			}
		}
	}
	if t.Failed() {
		return
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(*catalogReplayOut, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func replayCatalog(t *testing.T, catalogSize int, seed int64, policy string, workload simWorkload, warmup int) replayRun {
	t.Helper()
	sizes := make(map[string]int)
	largest := 0
	for _, request := range workload.requests {
		path := catalogPath(request.path)
		if size, ok := sizes[path]; ok && size != request.size {
			t.Fatalf("fixture size changed for %s", path)
		}
		sizes[path] = request.size
		largest = max(largest, request.size)
	}
	body := make([]byte, largest)
	var originRequests, originBytes atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size, ok := sizes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(size))
		w.Header().Set("Content-Type", "application/octet-stream")
		written, err := w.Write(body[:size])
		if err == nil && strings.HasPrefix(r.Header.Get("X-Playback-ID"), "measured-") {
			originRequests.Add(1)
			originBytes.Add(int64(written))
		}
	}))
	defer origin.Close()
	base, err := parseOrigin(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	reserved, protectInit, err := startupPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	edge := newEdge(base, transport, ".", cacheCapacity, reserved, io.Discard)
	edge.protectStartupInit = protectInit
	server := httptest.NewServer(edge)
	defer server.Close()

	result := replayRun{CatalogSize: catalogSize, Seed: seed, Policy: policy, ViewerSessions: workload.sessions - warmup}
	type sessionState struct{ startupRequests, startupHits int }
	states := make([]sessionState, workload.sessions)
	var hitBytes int64
	for _, request := range workload.requests {
		path := catalogPath(request.path)
		r, err := http.NewRequest(http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		measured := request.session >= warmup
		if measured {
			r.Header.Set("X-Playback-ID", "measured-"+strconv.Itoa(request.session))
		}
		response, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		bytesRead, readErr := io.Copy(io.Discard, response.Body)
		response.Body.Close()
		status := response.Header.Get("Cache-Status")
		hit := status == "edge; hit"
		if readErr != nil || bytesRead != int64(request.size) || response.StatusCode != http.StatusOK ||
			(!hit && status != "edge; fwd=uri-miss; stored") {
			t.Fatalf("%s: status %d, cache %q, bytes %d expected %d, error %v",
				path, response.StatusCode, status, bytesRead, request.size, readErr)
		}
		if !measured {
			continue
		}
		result.Requests++
		result.EdgeBytes += bytesRead
		if hit {
			hitBytes += bytesRead
		} else {
			result.OriginRequests++
		}
		switch request.kind {
		case "playlist", "init", "seg0":
			state := &states[request.session]
			state.startupRequests++
			if hit {
				state.startupHits++
			} else {
				result.StartupFetches++
				if request.kind != "seg0" {
					result.MetadataFetches++
				}
			}
		case "segment":
			result.LaterSegmentReads++
			if hit {
				result.LaterSegmentHits++
			}
		}
	}
	for session, state := range states[warmup:] {
		if state.startupRequests != 3 {
			t.Fatalf("session %d: expected manifest, init and first segment", warmup+session)
		}
		if state.startupHits == 3 {
			result.FullStartupHits++
		}
	}
	result.OriginBytes = originBytes.Load()
	if int64(result.OriginRequests) != originRequests.Load() || result.EdgeBytes-hitBytes != result.OriginBytes {
		t.Fatalf("HTTP cache decisions and independently measured origin traffic disagree: %+v", result)
	}
	return result
}

func catalogPath(path string) string {
	return "/hls/" + strings.TrimPrefix(path, "/media/")
}
