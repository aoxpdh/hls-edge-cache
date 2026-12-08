package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
)

const segmentPath = "/hls/bbb/v1/720p/segment-000.m4s"

type originFunc func(*http.Request) (*http.Response, error)

func (f originFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testEdge(t *testing.T, capacity int, transport originFunc, output io.Writer) *edge {
	t.Helper()
	origin, err := parseOrigin("http://origin:8080")
	if err != nil {
		t.Fatal(err)
	}
	return newEdge(origin, transport, ".", capacity, 0, output)
}

func originResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        make(http.Header),
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func request(t *testing.T, handler http.Handler, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func checkResponse(t *testing.T, w *httptest.ResponseRecorder, status int, body, cacheStatus string) {
	t.Helper()
	if w.Code != status || w.Body.String() != body || w.Header().Get("Cache-Status") != cacheStatus {
		t.Fatalf("status = %d, body = %q, Cache-Status = %q, want %d, %q, %q",
			w.Code, w.Body.String(), w.Header().Get("Cache-Status"), status, body, cacheStatus)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Request-ID") == "" {
		t.Fatalf("missing media response headers: %v", w.Header())
	}
}

func TestMissThenHit(t *testing.T) {
	const body = "\x00\xffmedia"
	var logs bytes.Buffer
	var calls []*http.Request
	edge := testEdge(t, cacheCapacity, func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r)
		return originResponse(http.StatusOK, body), nil
	}, &logs)

	miss := request(t, edge, http.MethodGet, "http://unused.invalid"+segmentPath+"?query=one", map[string]string{
		"X-Request-ID":  "client-supplied",
		"X-Playback-ID": "player-1.abc",
		"Cookie":        "session=private",
	})
	checkResponse(t, miss, 200, body, "edge; fwd=uri-miss; stored")
	hit := request(t, edge, http.MethodGet, segmentPath+"?query=two", map[string]string{"X-Playback-ID": "player_2"})
	checkResponse(t, hit, 200, body, "edge; hit")
	if len(calls) != 1 {
		t.Fatalf("origin calls = %d, want 1", len(calls))
	}
	missID, hitID := miss.Header().Get("X-Request-ID"), hit.Header().Get("X-Request-ID")
	if missID == "client-supplied" || hitID == missID {
		t.Fatalf("expected fresh request IDs, got %q and %q", missID, hitID)
	}
	upstream := calls[0]
	if upstream.URL.String() != "http://origin:8080"+segmentPath || upstream.Header.Get("X-Request-ID") != missID ||
		upstream.Header.Get("X-Playback-ID") != "player-1.abc" || upstream.Header.Get("Cookie") != "" {
		t.Fatalf("unexpected origin request: %s, %v", upstream.URL, upstream.Header)
	}
	for _, w := range []*httptest.ResponseRecorder{miss, hit} {
		if got := w.Header().Get("Content-Type"); got != "video/iso.segment" {
			t.Errorf("Content-Type = %q", got)
		}
	}
	entries := json.NewDecoder(&logs)
	for _, want := range []mediaLog{
		{RequestID: missID, PlaybackID: "player-1.abc", Path: segmentPath, Result: "MISS", Status: 200, Bytes: int64(len(body)), FillID: missID},
		{RequestID: hitID, PlaybackID: "player_2", Path: segmentPath, Result: "HIT", Status: 200, Bytes: int64(len(body))},
	} {
		var got mediaLog
		if err := entries.Decode(&got); err != nil {
			t.Fatal(err)
		}
		if (want.Result == "MISS") != (got.FillMS > 0) {
			t.Fatalf("fill_ms = %v for %s", got.FillMS, got.Result)
		}
		got.FillMS = 0
		if got != want {
			t.Fatalf("log = %+v, want %+v", got, want)
		}
	}
	if err := entries.Decode(&mediaLog{}); err != io.EOF {
		t.Fatalf("expected exactly two log entries, got %v", err)
	}
}

func TestDemoRoutesCompareBypassAndWarmCache(t *testing.T) {
	const body = "demo"
	const firstDemoSegment = demoMediaPath + "segment-000.m4s"
	var origins int
	edge := testEdge(t, 4096, func(r *http.Request) (*http.Response, error) {
		origins++
		return originResponse(http.StatusOK, body), nil
	}, io.Discard)
	bypass := map[string]string{"X-Cache-Mode": "bypass"}

	checkResponse(t, request(t, edge, http.MethodGet, firstDemoSegment, bypass), 200, body, "edge; fwd=bypass")
	if _, ok := edge.cache.get(firstDemoSegment); ok {
		t.Fatal("bypass populated the cache")
	}
	for i := range 2 {
		w := request(t, edge, http.MethodPost, "/demo/warm", nil)
		if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
			t.Fatalf("warm call %d returned %d %q", i, w.Code, w.Body.String())
		}
		if origins != 1+demoSegments+2 {
			t.Fatalf("warm call %d: got %d origin requests, want one bypass and one fetch per object", i, origins)
		}
	}
	checkResponse(t, request(t, edge, http.MethodGet, firstDemoSegment, bypass), 200, body, "edge; fwd=bypass")
	checkResponse(t, request(t, edge, http.MethodGet, firstDemoSegment, nil), 200, body, "edge; hit")
	if origins != 2+demoSegments+2 {
		t.Fatalf("want one additional origin request, got %d total", origins)
	}
}

func TestByteCapacityEvictsLeastRecentlyUsed(t *testing.T) {
	const playlist = "/hls/bbb/v1/720p/index.m3u8"
	const init = "/hls/bbb/v1/720p/init.mp4"
	bodies := map[string]string{segmentPath: "aaa", playlist: "bbb", init: "cccc"}
	edge := testEdge(t, 7, func(r *http.Request) (*http.Response, error) {
		return originResponse(200, bodies[r.URL.Path]), nil
	}, io.Discard)

	for _, step := range []struct {
		path, cacheStatus, contentType string
	}{
		{segmentPath, "edge; fwd=uri-miss; stored", "video/iso.segment"},
		{playlist, "edge; fwd=uri-miss; stored", "application/vnd.apple.mpegurl"},
		{segmentPath, "edge; hit", "video/iso.segment"},
		{init, "edge; fwd=uri-miss; stored", "video/mp4"},
		{segmentPath, "edge; hit", "video/iso.segment"},
		{playlist, "edge; fwd=uri-miss; stored", "application/vnd.apple.mpegurl"},
	} {
		w := request(t, edge, http.MethodGet, step.path, nil)
		checkResponse(t, w, 200, bodies[step.path], step.cacheStatus)
		if got := w.Header().Get("Content-Type"); got != step.contentType {
			t.Fatalf("Content-Type for %s = %q, want %q", step.path, got, step.contentType)
		}
	}
}

func TestStartupReservationIsolatesEviction(t *testing.T) {
	const (
		second    = "/hls/bbb/v1/720p/segment-001.m4s"
		later     = "/hls/bbb/v1/720p/segment-002.m4s"
		playlist  = "/hls/bbb/v1/720p/index.m3u8"
		oversized = "/hls/other/v1/720p/segment-000.m4s"
		other     = "/hls/other/v1/720p/segment-001.m4s"
		miss      = "edge; fwd=uri-miss; stored"
		hit       = "edge; hit"
	)
	bodies := map[string]string{
		segmentPath: "aaa", second: "bbb", later: "cccc", playlist: "ddd",
		oversized: "too-big", other: "eee",
	}
	origin, err := parseOrigin("http://origin:8080")
	if err != nil {
		t.Fatal(err)
	}
	edge := newEdge(origin, originFunc(func(r *http.Request) (*http.Response, error) {
		return originResponse(http.StatusOK, bodies[r.URL.Path]), nil
	}), ".", 12, 6, io.Discard)

	for _, step := range []struct{ path, cacheStatus string }{
		{segmentPath, miss}, {second, miss},
		{later, miss}, {playlist, miss},
		{segmentPath, hit}, {second, hit},
		{oversized, "edge; fwd=uri-miss"}, {oversized, "edge; fwd=uri-miss"},
		{other, miss}, {second, hit}, {playlist, hit},
		{segmentPath, miss}, {later, miss},
	} {
		w := request(t, edge, http.MethodGet, step.path, nil)
		checkResponse(t, w, http.StatusOK, bodies[step.path], step.cacheStatus)
	}
}

func TestConcurrentMediaRequests(t *testing.T) {
	edge := testEdge(t, 96, func(r *http.Request) (*http.Response, error) {
		return originResponse(200, r.URL.Path), nil
	}, io.Discard)
	var pending sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 64; i++ {
		media := "/hls/bbb/v1/720p/segment-" + strconv.Itoa(i%8) + ".m4s"
		pending.Add(1)
		go func() {
			defer pending.Done()
			<-start
			w := request(t, edge, http.MethodGet, media, nil)
			if w.Code != 200 || w.Body.String() != media {
				t.Errorf("GET %s: got %d %q", media, w.Code, w.Body.String())
			}
		}()
	}
	close(start)
	pending.Wait()
}

func TestFailedOrUnstoreableResponsesCannotPolluteCache(t *testing.T) {
	for _, tc := range []struct {
		name       string
		change     func(*http.Response)
		wantStatus int
		wantBody   string
	}{
		{"not found", func(r *http.Response) { r.StatusCode = 404 }, 404, "bad"},
		{"partial content", func(r *http.Response) {
			r.StatusCode = 206
			r.Header.Set("Content-Range", "bytes 0-2/10")
		}, 206, "bad"},
		{"mislabelled partial content", func(r *http.Response) {
			r.Header.Set("Content-Range", "bytes 0-2/10")
		}, 502, "unexpected origin content range\n"},
		{"length mismatch", func(r *http.Response) { r.ContentLength = 4 }, 502, "incomplete origin response\n"},
		{"read error", func(r *http.Response) {
			r.ContentLength = -1
			r.Body = io.NopCloser(io.MultiReader(r.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
		}, 502, "incomplete origin response\n"},
		{"redirect", func(r *http.Response) {
			r.StatusCode = 302
			r.Header.Set("Location", "http://unused.invalid/redirect")
		}, 502, "unexpected origin redirect\n"},
		{"over capacity", func(r *http.Response) {
			r.ContentLength = 5
			r.Body = io.NopCloser(strings.NewReader("large"))
		}, 200, "large"},
		{"over capacity with unknown length", func(r *http.Response) {
			r.ContentLength = -1
			r.Body = io.NopCloser(strings.NewReader("large object"))
		}, 200, "large object"},
		{"close-delimited", func(r *http.Response) {
			r.ProtoMajor = 1
			r.ContentLength = -1
		}, 200, "bad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			edge := testEdge(t, 4, func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Host != "origin:8080" {
					t.Fatalf("unexpected origin host: %s", r.URL.Host)
				}
				if calls == 1 {
					response := originResponse(200, "bad")
					tc.change(response)
					return response, nil
				}
				return originResponse(200, "good"), nil
			}, io.Discard)
			first := request(t, edge, http.MethodGet, segmentPath, nil)
			checkResponse(t, first, tc.wantStatus, tc.wantBody, "edge; fwd=uri-miss")
			if got := first.Header().Get("Location"); got != "" {
				t.Fatalf("unexpected Location header: %q", got)
			}
			checkResponse(t, request(t, edge, http.MethodGet, segmentPath, nil), 200, "good", "edge; fwd=uri-miss; stored")
			checkResponse(t, request(t, edge, http.MethodGet, segmentPath, nil), 200, "good", "edge; hit")
			if calls != 2 {
				t.Fatalf("origin calls = %d, want 2", calls)
			}
		})
	}
}

func TestRangeAndHeadUseCompleteCacheOrBypass(t *testing.T) {
	const multipartType = "multipart/byteranges; boundary=parts"
	const multipartBody = "--parts\r\nContent-Range: bytes 0-0/6\r\n\r\na\r\n" +
		"--parts\r\nContent-Range: bytes 3-3/6\r\n\r\nd\r\n--parts--\r\n"
	var logs bytes.Buffer
	calls := 0
	edge := testEdge(t, 16, func(r *http.Request) (*http.Response, error) {
		calls++
		switch {
		case r.Method == http.MethodHead:
			response := originResponse(200, "")
			response.ContentLength = 6
			return response, nil
		case r.Header.Get("Range") == "bytes=1-2":
			response := originResponse(206, "bc")
			response.Header.Set("Content-Range", "bytes 1-2/6")
			return response, nil
		case r.Header.Get("Range") == "bytes=0-0,3-3":
			response := originResponse(206, multipartBody)
			response.Header.Set("Content-Type", multipartType)
			return response, nil
		default:
			return originResponse(200, "abcdef"), nil
		}
	}, &logs)
	multipart := request(t, edge, http.MethodGet, segmentPath, map[string]string{"Range": "bytes=0-0,3-3"})
	checkResponse(t, multipart, 206, multipartBody, "edge; fwd=bypass")
	if got := multipart.Header().Get("Content-Type"); got != multipartType {
		t.Fatalf("multipart Content-Type = %q, want %q", got, multipartType)
	}
	logs.Reset()

	for _, want := range []struct {
		method, byteRange, body, cacheStatus, contentRange, length, result string
		status                                                             int
	}{
		{"GET", "bytes=1-2", "bc", "edge; fwd=bypass", "bytes 1-2/6", "2", "BYPASS", 206},
		{"HEAD", "", "", "edge; fwd=bypass", "", "6", "BYPASS", 200},
		{"GET", "", "abcdef", "edge; fwd=uri-miss; stored", "", "6", "MISS", 200},
		{"GET", "bytes=1-2", "bc", "edge; hit", "bytes 1-2/6", "2", "HIT", 206},
		{"HEAD", "", "", "edge; hit", "", "6", "HIT", 200},
		{"GET", "bytes=99-", "invalid range: failed to overlap\n", "edge; hit", "bytes */6", "", "HIT", 416},
	} {
		w := request(t, edge, want.method, segmentPath, map[string]string{"Range": want.byteRange})
		checkResponse(t, w, want.status, want.body, want.cacheStatus)
		if w.Header().Get("Content-Range") != want.contentRange || w.Header().Get("Content-Length") != want.length {
			t.Fatalf("unexpected length or range: %v", w.Header())
		}
		var got mediaLog
		if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &got); err != nil ||
			got.Result != want.result || got.Bytes != int64(len(want.body)) || got.Status != want.status {
			t.Fatalf("unexpected log: %+v (%v)", got, err)
		}
		logs.Reset()
	}
	if calls != 4 {
		t.Fatalf("origin calls = %d, want 4", calls)
	}
}

func TestRoutingAndPlaybackValidation(t *testing.T) {
	calls := 0
	edge := testEdge(t, 16, func(r *http.Request) (*http.Response, error) {
		calls++
		if got := r.Header.Get("X-Playback-ID"); got != "" {
			t.Errorf("invalid playback ID forwarded: %q", got)
		}
		return originResponse(200, "full"), nil
	}, io.Discard)

	for _, alias := range []string{
		"/hls", "/%68ls/bbb/v1/720p/init.mp4", "/hls/bbb/v1/%3720p/init.mp4",
		"/hls%2Fbbb/v1/720p/init.mp4", "/hls/bbb/v1/../v1/720p/init.mp4",
		"/other/../hls/bbb/v1/720p/init.mp4", "//hls/bbb/v1/720p/init.mp4",
		"/hls/bbb/latest/720p/init.mp4", "/hls/bbb/v1/720p/segment-no.m4s",
	} {
		checkResponse(t, request(t, edge, http.MethodGet, alias, nil), 400, "invalid HLS path\n", "")
	}
	checkResponse(t, request(t, edge, http.MethodPost, segmentPath, nil), 405, "method not allowed\n", "")
	if calls != 0 {
		t.Fatalf("rejected paths or methods reached origin: %d calls", calls)
	}
	for _, values := range [][]string{{"invalid ID"}, {strings.Repeat("a", 129)}, {"one", "two"}} {
		r := httptest.NewRequest(http.MethodGet, segmentPath, nil)
		r.Header["X-Playback-Id"] = values
		r.Header.Set("Range", "bytes=0-1")
		w := httptest.NewRecorder()
		edge.ServeHTTP(w, r)
		checkResponse(t, w, 200, "full", "edge; fwd=bypass")
	}

	health := request(t, edge, http.MethodGet, "/healthz", nil)
	if health.Code != 200 || health.Body.String() != "ok\n" {
		t.Fatalf("health = %d %q", health.Code, health.Body.String())
	}
	static := request(t, edge, http.MethodGet, "/go.mod", nil)
	if static.Code != 200 || !strings.HasPrefix(static.Body.String(), "module hls-edge-cache") {
		t.Fatalf("static file = %d %q", static.Code, static.Body.String())
	}
	if calls != 3 {
		t.Fatalf("origin calls = %d, want 3", calls)
	}
}
