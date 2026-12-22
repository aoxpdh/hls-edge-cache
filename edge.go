package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	mediaPath      = regexp.MustCompile(`^/hls/[A-Za-z0-9_-]+/v[0-9]+/[A-Za-z0-9_-]+/(?:index\.m3u8|init\.mp4|segment-[0-9]+\.m4s)$`)
	startupSegment = regexp.MustCompile(`/segment-0*[01]\.m4s$`)
	playbackID     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

const (
	// statusClientClosed is logged (never sent) when the client went away first,
	// following the nginx convention, so it is not mistaken for an origin failure.
	statusClientClosed = 499
	// sharedErrorLimit bounds the non-200 origin bodies that are shared with waiters.
	sharedErrorLimit = 64 << 10
)

type edge struct {
	origin             *url.URL
	client             *http.Client
	originTimeout      time.Duration
	web                http.Handler
	cache              *byteCache
	startupCache       *byteCache
	protectStartupInit bool
	fills              *flightGroup
	// noCollapse gives every miss its own origin fill (COALESCE=off), for comparison.
	noCollapse bool
	logger     *log.Logger
}

func newEdge(origin *url.URL, transport http.RoundTripper, webRoot string, capacity, startupCapacity int, output io.Writer) *edge {
	var startupCache *byteCache
	if startupCapacity > 0 {
		startupCache = newByteCache(startupCapacity)
	}
	return &edge{
		origin: origin,
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		originTimeout: 30 * time.Second,
		web:           http.FileServer(http.Dir(webRoot)),
		cache:         newByteCache(capacity - startupCapacity),
		startupCache:  startupCache,
		fills:         newFlightGroup(),
		logger:        log.New(output, "", 0),
	}
}

func startupObject(p string, protectInit bool) bool {
	return startupSegment.MatchString(p) ||
		protectInit && (strings.HasSuffix(p, "/init.mp4") || strings.HasSuffix(p, ".m3u8"))
}

func (e *edge) cacheFor(p string) *byteCache {
	if e.startupCache != nil && startupObject(p, e.protectStartupInit) {
		return e.startupCache
	}
	return e.cache
}

func inMediaNamespace(p string) bool {
	return p == "/hls" || strings.HasPrefix(p, "/hls/")
}

func (e *edge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// FileServer cleans paths, so reserve aliases that would reach this namespace there too.
	switch {
	case inMediaNamespace(r.URL.Path) || inMediaNamespace(path.Clean("/"+r.URL.Path)):
		e.serveMedia(w, r)
	case r.URL.Path == "/demo/warm":
		e.warmDemo(w, r)
	case r.URL.Path == "/demo/burst":
		e.burstDemo(w, r)
	case r.URL.Path == "/healthz":
		if !allowRead(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", "3")
		if r.Method == http.MethodGet {
			io.WriteString(w, "ok\n")
		}
	default:
		e.web.ServeHTTP(w, r)
	}
}

func allowRead(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

type mediaLog struct {
	RequestID  string `json:"request_id"`
	PlaybackID string `json:"playback_id"`
	Path       string `json:"path"`
	Result     string `json:"result"`
	Status     int    `json:"status"`
	Bytes      int64  `json:"bytes"`
	// FillID is the request ID of the shared origin fill this response waited for.
	FillID string `json:"fill_request_id,omitempty"`
	// FillMS is the time from sending the origin request to the last body byte,
	// logged by the request that started the fill.
	FillMS float64 `json:"fill_ms,omitempty"`
}

type mediaResponse struct {
	http.ResponseWriter
	head        bool
	status      int
	bytes       int64
	writeFailed bool
}

func (w *mediaResponse) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	// ServeContent may clear Cache-Control when it rejects a Range.
	w.Header().Set("Cache-Control", "no-store")
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *mediaResponse) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.head {
		return len(body), nil
	}
	n, err := w.ResponseWriter.Write(body)
	w.bytes += int64(n)
	if err != nil {
		w.writeFailed = true
	}
	return n, err
}

func (e *edge) serveMedia(writer http.ResponseWriter, r *http.Request) {
	w := &mediaResponse{ResponseWriter: writer, head: r.Method == http.MethodHead}
	entry := mediaLog{Path: r.URL.Path, Result: "BYPASS"}
	if values := r.Header.Values("X-Playback-ID"); len(values) == 1 && playbackID.MatchString(values[0]) {
		entry.PlaybackID = values[0]
	}
	defer func() {
		entry.Status = w.status
		// A response that was never finished because the client left is not an edge or origin error.
		if r.Context().Err() != nil && (w.status == 0 || w.writeFailed) {
			entry.Status = statusClientClosed
		}
		entry.Bytes = w.bytes
		line, _ := json.Marshal(entry)
		e.logger.Print(string(line))
	}()

	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		http.Error(w, "could not create request ID", http.StatusInternalServerError)
		return
	}
	entry.RequestID = hex.EncodeToString(id[:])
	w.Header().Set("X-Request-ID", entry.RequestID)
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if r.URL.EscapedPath() != entry.Path || !mediaPath.MatchString(entry.Path) {
		http.Error(w, "invalid HLS path", http.StatusBadRequest)
		return
	}
	if !allowRead(w, r) {
		return
	}

	cache := e.cacheFor(entry.Path)
	byteRange := r.Header.Get("Range")
	if r.Header.Get("X-Cache-Mode") == "bypass" {
		w.Header().Set("Cache-Status", "edge; fwd=bypass")
		e.fetch(w, r, entry, byteRange, cache)
		return
	}
	if body, ok := cache.get(entry.Path); ok {
		entry.Result = "HIT"
		w.Header().Set("Cache-Status", "edge; hit")
		serveComplete(w, r, body)
		return
	}

	if r.Method != http.MethodGet || byteRange != "" {
		// HEAD and Range requests are relayed and never fill or join a fill.
		w.Header().Set("Cache-Status", "edge; fwd=bypass")
		e.fetch(w, r, entry, byteRange, cache)
		return
	}
	e.serveMiss(w, r, &entry, cache)
}

// serveMiss joins (or starts) the single origin fill for a complete GET miss.
func (e *edge) serveMiss(w *mediaResponse, r *http.Request, entry *mediaLog, cache *byteCache) {
	fillID := entry.RequestID
	key := entry.Path
	// The burst demo can turn collapsing off for its own simulated viewers only;
	// the flag lives in the request context, which no client can set.
	if e.noCollapse || r.Context().Value(noCollapseKey{}) != nil {
		key += "#" + fillID // a key no other request shares
	}
	f, leader := e.fills.join(key, func() fillResult {
		return e.fill(entry.Path, fillID, entry.PlaybackID, cache)
	})
	entry.Result = "MISS"
	if leader {
		// The fill is bounded by originTimeout. The leader waits for it even if its
		// client leaves, because it alone may have to close a handed-off response.
		<-f.done
	} else {
		entry.Result = "COLLAPSED"
		select {
		case <-f.done:
		case <-r.Context().Done():
			return // logged as 499; the fill continues for the others
		}
	}
	res := f.result
	entry.FillID = res.fillID
	if leader {
		entry.FillMS = res.fillMS
		if res.handoff != nil {
			defer res.handoff.Body.Close()
		}
	}
	if r.Context().Err() != nil {
		return // logged as 499
	}

	switch {
	case res.cached:
		entry.Result = "HIT"
		w.Header().Set("Cache-Status", "edge; hit")
		serveComplete(w, r, res.body)
	case res.failure != 0:
		w.Header().Set("Cache-Status", "edge; fwd=uri-miss")
		http.Error(w, res.message, res.failure)
	case res.fallback() && leader:
		w.Header().Set("Cache-Status", "edge; fwd=uri-miss")
		relay(w, r, res.handoff, res.handoffBody)
	case res.fallback():
		// The object cannot be shared from memory, so this client fetches it on its own.
		entry.Result = "BYPASS"
		w.Header().Set("Cache-Status", "edge; fwd=uri-miss; detail=uncacheable")
		e.fetch(w, r, *entry, "", cache)
	case res.status != http.StatusOK:
		w.Header().Set("Cache-Status", "edge; fwd=uri-miss")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(res.body)))
		w.WriteHeader(res.status)
		w.Write(res.body)
	default:
		// RFC 9211: the leader's request stored the object; others were collapsed into it.
		status := "edge; fwd=uri-miss"
		if !leader {
			status += "; collapsed"
		} else if res.stored {
			status += "; stored"
		}
		w.Header().Set("Cache-Status", status)
		serveComplete(w, r, res.body)
	}
}

// fill fetches one complete object from the origin for every client waiting on it.
// It is detached from all client requests and bounded by its own timeout.
func (e *edge) fill(p, fillID, playback string, cache *byteCache) (out fillResult) {
	result := fillResult{fillID: fillID}
	// Another fill may have stored the object after this request missed the cache.
	if body, ok := cache.get(p); ok {
		result.body, result.cached = body, true
		return result
	}
	fail := func(status int, message string) fillResult {
		result.failure, result.message = status, message
		return result
	}
	// The timeout also covers a handed-off body, so its cancel runs when the leader closes it.
	ctx, cancel := context.WithTimeout(context.Background(), e.originTimeout)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, e.origin.JoinPath(p).String(), nil)
	if err != nil {
		cancel()
		return fail(http.StatusBadGateway, "invalid origin request")
	}
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("X-Request-ID", fillID)
	if playback != "" {
		request.Header.Set("X-Playback-ID", playback)
	}
	started := time.Now()
	defer func() { out.fillMS = float64(time.Since(started).Microseconds()) / 1000 }()
	response, err := e.client.Do(request)
	if err != nil {
		status := failureStatus(ctx, err)
		cancel()
		if status == http.StatusGatewayTimeout {
			return fail(status, "origin request timed out")
		}
		return fail(status, "origin request failed")
	}
	handedOff := false
	defer func() {
		if !handedOff {
			response.Body.Close()
			cancel()
		}
	}()
	switch {
	case response.StatusCode >= 300 && response.StatusCode < 400:
		return fail(http.StatusBadGateway, "unexpected origin redirect")
	case !identityEncoded(response):
		return fail(http.StatusBadGateway, "unexpected origin content encoding")
	case response.StatusCode == http.StatusOK && response.Header.Get("Content-Range") != "":
		return fail(http.StatusBadGateway, "unexpected origin content range")
	}

	if response.StatusCode != http.StatusOK {
		body, err := io.ReadAll(io.LimitReader(response.Body, sharedErrorLimit+1))
		if err != nil || len(body) > sharedErrorLimit {
			return fail(http.StatusBadGateway, "incomplete origin response")
		}
		result.status, result.body = response.StatusCode, body
		return result
	}

	handoff := func(body io.Reader) fillResult {
		handedOff = true
		response.Body = closeFunc{response.Body, cancel}
		result.handoff, result.handoffBody = response, body
		return result
	}
	limit := int64(cache.capacity)
	// A close-delimited HTTP/1 body has no framing to verify a clean EOF.
	closeDelimited := response.ProtoMajor == 1 && response.ContentLength < 0 && len(response.TransferEncoding) == 0
	if response.ContentLength > limit || closeDelimited {
		return handoff(response.Body)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		if failureStatus(ctx, err) == http.StatusGatewayTimeout {
			return fail(http.StatusGatewayTimeout, "origin request timed out")
		}
		return fail(http.StatusBadGateway, "incomplete origin response")
	}
	if response.ContentLength >= 0 && int64(len(body)) != response.ContentLength {
		return fail(http.StatusBadGateway, "incomplete origin response")
	}
	if int64(len(body)) > limit {
		return handoff(io.MultiReader(bytes.NewReader(body), response.Body))
	}
	result.status, result.body = http.StatusOK, body
	result.stored = cache.add(p, body)
	return result
}

// closeFunc runs done after closing the body it wraps.
type closeFunc struct {
	io.ReadCloser
	done func()
}

func (c closeFunc) Close() error {
	err := c.ReadCloser.Close()
	c.done()
	return err
}

func failureStatus(ctx context.Context, err error) int {
	var timeout interface{ Timeout() bool }
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
		(errors.As(err, &timeout) && timeout.Timeout()) {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

func identityEncoded(response *http.Response) bool {
	encoding := response.Header.Get("Content-Encoding")
	return encoding == "" || strings.EqualFold(encoding, "identity")
}

// fetch relays one request to the origin for this client only. It is used for
// bypass, HEAD and Range requests and for objects that cannot be shared.
func (e *edge) fetch(w *mediaResponse, r *http.Request, entry mediaLog, byteRange string, cache *byteCache) {
	target := e.origin.JoinPath(entry.Path)
	ctx, cancel := context.WithTimeout(r.Context(), e.originTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, r.Method, target.String(), nil)
	if err != nil {
		http.Error(w, "invalid origin request", http.StatusBadGateway)
		return
	}
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("X-Request-ID", entry.RequestID)
	if entry.PlaybackID != "" {
		request.Header.Set("X-Playback-ID", entry.PlaybackID)
	}
	if r.Method == http.MethodGet && byteRange != "" {
		request.Header.Set("Range", byteRange)
		if ifRange := r.Header.Get("If-Range"); ifRange != "" {
			request.Header.Set("If-Range", ifRange)
		}
	}

	response, err := e.client.Do(request)
	if err != nil {
		if r.Context().Err() != nil {
			return // the client left first; logged as 499
		}
		status := failureStatus(ctx, err)
		http.Error(w, "origin request failed", status)
		return
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		http.Error(w, "unexpected origin redirect", http.StatusBadGateway)
		return
	}
	if !identityEncoded(response) {
		http.Error(w, "unexpected origin content encoding", http.StatusBadGateway)
		return
	}
	if response.StatusCode == http.StatusOK && response.Header.Get("Content-Range") != "" {
		http.Error(w, "unexpected origin content range", http.StatusBadGateway)
		return
	}
	relay(w, r, response, response.Body)
}

func mediaType(p string) string {
	switch path.Ext(p) {
	case ".m3u8":
		return "application/vnd.apple.mpegurl"
	case ".mp4":
		return "video/mp4"
	default:
		return "video/iso.segment"
	}
}

func serveComplete(w *mediaResponse, r *http.Request, body []byte) {
	w.Header().Set("Content-Type", mediaType(r.URL.Path))
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		return
	}
	http.ServeContent(w, r, path.Base(r.URL.Path), time.Time{}, bytes.NewReader(body))
}

func relay(w *mediaResponse, r *http.Request, response *http.Response, body io.Reader) {
	status := response.StatusCode
	contentType := "text/plain; charset=utf-8"
	if status == http.StatusOK || status == http.StatusPartialContent {
		contentType = mediaType(r.URL.Path)
	}
	if status == http.StatusPartialContent {
		originType := response.Header.Get("Content-Type")
		if parsed, params, err := mime.ParseMediaType(originType); err == nil &&
			parsed == "multipart/byteranges" && params["boundary"] != "" {
			contentType = originType
		}
	}
	w.Header().Set("Content-Type", contentType)
	for _, field := range []string{"Accept-Ranges", "Content-Range"} {
		if value := response.Header.Get(field); value != "" {
			w.Header().Set(field, value)
		}
	}
	if response.ContentLength >= 0 && status != http.StatusNoContent {
		w.Header().Set("Content-Length", strconv.FormatInt(response.ContentLength, 10))
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead && status != http.StatusNoContent {
		if _, err := io.Copy(w, body); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}
