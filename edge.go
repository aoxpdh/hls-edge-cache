package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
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

type edge struct {
	origin       *url.URL
	client       *http.Client
	web          http.Handler
	cache        *byteCache
	startupCache *byteCache
	logger       *log.Logger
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
			Timeout:   30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		web:          http.FileServer(http.Dir(webRoot)),
		cache:        newByteCache(capacity - startupCapacity),
		startupCache: startupCache,
		logger:       log.New(output, "", 0),
	}
}

func (e *edge) cacheFor(p string) *byteCache {
	if e.startupCache != nil && startupSegment.MatchString(p) {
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
}

type mediaResponse struct {
	http.ResponseWriter
	head   bool
	status int
	bytes  int64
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

	if r.Method == http.MethodGet && byteRange == "" {
		entry.Result = "MISS"
		w.Header().Set("Cache-Status", "edge; fwd=uri-miss")
	} else {
		w.Header().Set("Cache-Status", "edge; fwd=bypass")
	}
	e.fetch(w, r, entry, byteRange, cache)
}

func (e *edge) fetch(w *mediaResponse, r *http.Request, entry mediaLog, byteRange string, cache *byteCache) {
	target := e.origin.JoinPath(entry.Path)
	request, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), nil)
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
		http.Error(w, "origin request failed", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		http.Error(w, "unexpected origin redirect", http.StatusBadGateway)
		return
	}
	if encoding := response.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		http.Error(w, "unexpected origin content encoding", http.StatusBadGateway)
		return
	}
	if response.StatusCode == http.StatusOK && response.Header.Get("Content-Range") != "" {
		http.Error(w, "unexpected origin content range", http.StatusBadGateway)
		return
	}

	limit := int64(cache.capacity)
	// A close-delimited HTTP/1 body has no framing to verify a clean EOF.
	closeDelimited := response.ProtoMajor == 1 && response.ContentLength < 0 && len(response.TransferEncoding) == 0
	if entry.Result != "MISS" || response.StatusCode != http.StatusOK || response.ContentLength > limit || closeDelimited {
		relay(w, r, response, response.Body)
		return
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || (response.ContentLength >= 0 && int64(len(body)) != response.ContentLength) {
		http.Error(w, "incomplete origin response", http.StatusBadGateway)
		return
	}
	if int64(len(body)) > limit {
		relay(w, r, response, io.MultiReader(bytes.NewReader(body), response.Body))
		return
	}
	if cache.add(entry.Path, body) {
		w.Header().Set("Cache-Status", "edge; fwd=uri-miss; stored")
	}
	serveComplete(w, r, body)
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
