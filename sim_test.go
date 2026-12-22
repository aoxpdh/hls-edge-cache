package main

import "testing"

func TestEdgePolicyMatchesServerCache(t *testing.T) {
	// The simulated LRU must make exactly the decisions of the server's byteCache.
	p := newEdgePolicy(3<<20, 0, false)
	direct := newByteCache(3 << 20)
	body := make([]byte, 1<<20)
	for _, path := range []string{"/a", "/b", "/a", "/c", "/d", "/b", "/a", "/c"} {
		_, want := direct.get(path)
		if !want {
			direct.add(path, body)
		}
		if got := p.request(path, len(body)); got != want {
			t.Fatalf("%s: simulated hit %v, server cache hit %v", path, got, want)
		}
	}
}

func TestStartupPoolsRouteLikeTheEdge(t *testing.T) {
	p := newEdgePolicy(32<<20, 8<<20, true)
	plain := newEdgePolicy(32<<20, 8<<20, false)
	for path, wantStartup := range map[string]bool{
		"/media/c001/v1/720p/segment-000.m4s": true,
		"/media/c001/v1/720p/segment-001.m4s": true,
		"/media/c001/v1/720p/segment-002.m4s": false,
		"/media/c001/v1/720p/init.mp4":        true,
		"/media/c001/v1/720p/index.m3u8":      true,
	} {
		if got := p.cacheFor(path) == p.startup; got != wantStartup {
			t.Fatalf("protect-init routing of %s: startup=%v", path, got)
		}
		wantPlain := wantStartup && startupSegment.MatchString(path)
		if got := plain.cacheFor(path) == plain.startup; got != wantPlain {
			t.Fatalf("server routing of %s: startup=%v", path, got)
		}
	}
}

func TestAgingLFUForgetsOldPopularity(t *testing.T) {
	p := newLFUPolicy(2, 4)
	for i := 0; i < 3; i++ {
		p.request("/old", 1)
	}
	p.request("/new", 1)
	p.request("/new", 1) // aging halves counts here: old 3->1, new 2->1
	p.request("/third", 1)
	if _, ok := p.items["/old"]; ok {
		t.Fatalf("aged-out object kept: %+v", p.items)
	}
	if p.used > p.capacity {
		t.Fatalf("used %d over capacity %d", p.used, p.capacity)
	}
}

func TestWorkloadIsReproducibleAndOrdered(t *testing.T) {
	a := buildWorkload(7, 20, 200, 1.0, 2)
	b := buildWorkload(7, 20, 200, 1.0, 2)
	if len(a.requests) != len(b.requests) || len(a.requests) == 0 {
		t.Fatalf("lengths %d %d", len(a.requests), len(b.requests))
	}
	for i := range a.requests {
		if a.requests[i] != b.requests[i] {
			t.Fatalf("request %d differs", i)
		}
		if i > 0 && a.requests[i].at < a.requests[i-1].at {
			t.Fatalf("request %d out of order", i)
		}
	}
}
