package main

import (
	"fmt"
	"net/http"
)

const (
	demoMediaPath = "/hls/charge/v1/720p/"
	demoSegments  = 30
)

func (e *edge) warmDemo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// The demo always plays the fixed 60-second clip from prepare-media.sh.
	objects := []string{"index.m3u8", "init.mp4"}
	for i := 0; i < demoSegments; i++ {
		objects = append(objects, fmt.Sprintf("segment-%03d.m4s", i))
	}
	for _, object := range objects {
		if r.Context().Err() != nil {
			return
		}
		request, err := http.NewRequestWithContext(r.Context(), http.MethodGet, demoMediaPath+object, nil)
		if err != nil {
			http.Error(w, "invalid demo media path", http.StatusInternalServerError)
			return
		}
		sink := &warmResponse{header: make(http.Header)}
		e.serveMedia(sink, request)
		cacheStatus := sink.header.Get("Cache-Status")
		if sink.status != http.StatusOK || !warmed(cacheStatus) {
			http.Error(w, "could not warm demo cache", http.StatusBadGateway)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// Discard the warmed bodies at the edge so they are not downloaded to the browser.
type warmResponse struct {
	header http.Header
	status int
}

func (w *warmResponse) Header() http.Header         { return w.header }
func (w *warmResponse) WriteHeader(code int)        { w.status = code }
func (w *warmResponse) Write(p []byte) (int, error) { return len(p), nil }

// warmed reports whether serveMedia left the object in the edge cache.
func warmed(cacheStatus string) bool {
	switch cacheStatus {
	case "edge; hit", "edge; fwd=uri-miss; stored", "edge; fwd=uri-miss; collapsed":
		return true
	}
	return false
}
