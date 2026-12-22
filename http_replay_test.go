package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHTTPReplayMatchesCacheSimulation(t *testing.T) {
	// Scale the objects and capacities for a short loopback check. The long
	// synthetic workload's timing and policy estimates are reported separately.
	const capacity = 96 << 10
	const reserved = capacity / 4
	workload := buildWorkload(7, 12, 60, 1.0, 2)
	if len(workload.requests) == 0 {
		t.Fatal("empty workload")
	}
	paths := make([]string, len(workload.requests))
	objects := make(map[string][]byte)
	for i, req := range workload.requests {
		path := "/hls/" + strings.TrimPrefix(req.path, "/media/")
		paths[i] = path
		size := max(1, req.size/512)
		if body, ok := objects[path]; ok && len(body) != size {
			t.Fatalf("fixture size changed for %s", path)
		}
		if _, ok := objects[path]; !ok {
			objects[path] = bytes.Repeat([]byte{byte(len(objects))}, size)
		}
	}
	for _, tc := range []struct {
		name        string
		reservation int
		protectInit bool
	}{
		{"lru", 0, false},
		{"startup-reserved", reserved, false},
		{"startup+init-reserved", reserved, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var originCalls atomic.Int64
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				originCalls.Add(1)
				body, ok := objects[r.URL.Path]
				if !ok {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write(body)
			}))
			defer origin.Close()
			originURL, err := parseOrigin(origin.URL)
			if err != nil {
				t.Fatal(err)
			}
			transport := &http.Transport{}
			defer transport.CloseIdleConnections()
			edge := newEdge(originURL, transport, ".", capacity, tc.reservation, io.Discard)
			edge.protectStartupInit = tc.protectInit
			server := httptest.NewServer(edge)
			defer server.Close()
			policy := newEdgePolicy(capacity, tc.reservation, tc.protectInit)
			hits := 0
			for i, path := range paths {
				wantBody := objects[path]
				wantHit := policy.request(path, len(wantBody))
				response, err := server.Client().Get(server.URL + path)
				if err != nil {
					t.Fatal(err)
				}
				body, readErr := io.ReadAll(response.Body)
				response.Body.Close()
				status := response.Header.Get("Cache-Status")
				if readErr != nil || response.StatusCode != http.StatusOK || !bytes.Equal(body, wantBody) {
					t.Fatalf("request %d, invalid media response for %s: %d, %v", i, path, response.StatusCode, readErr)
				}
				wantStatus := "edge; fwd=uri-miss; stored"
				if wantHit {
					wantStatus = "edge; hit"
					hits++
				}
				if status != wantStatus {
					t.Fatalf("request %d %s: Cache-Status %q, simulator expects %q", i, path, status, wantStatus)
				}
			}
			if misses := len(paths) - hits; originCalls.Load() != int64(misses) {
				t.Fatalf("origin fetches %d, expected %d", originCalls.Load(), misses)
			}
			t.Logf("matched %d/%d HTTP decisions; %d cache hits and %d origin fetches", len(paths), len(paths), hits, originCalls.Load())
		})
	}
}

func TestExperimentalPolicyConfiguration(t *testing.T) {
	capacity, protectInit, err := startupPolicy("startup+init-reserved")
	if err != nil || capacity != startupCacheCapacity || !protectInit {
		t.Fatalf("experimental policy: %d, %v, %v", capacity, protectInit, err)
	}
	capacity, protectInit, err = startupPolicy("startup-reserved")
	if err != nil || capacity != startupCacheCapacity || protectInit {
		t.Fatalf("default policy: %d, %v, %v", capacity, protectInit, err)
	}
}
