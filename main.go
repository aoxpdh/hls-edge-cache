package main

import (
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"time"
)

const (
	cacheCapacity        = 32 << 20
	startupCacheCapacity = 8 << 20
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "simulate" {
		os.Exit(runSimulation(os.Args[2:], os.Stdout))
	}
	origin, err := parseOrigin(envOr("ORIGIN_URL", "http://origin:8080"))
	if err != nil {
		log.Fatal(err)
	}
	startupCapacity, protectInit, err := startupPolicy(envOr("CACHE_POLICY", "startup-reserved"))
	if err != nil {
		log.Fatal(err)
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	edge := newEdge(origin, transport, envOr("WEB_ROOT", "web"), cacheCapacity, startupCapacity, os.Stdout)
	edge.protectStartupInit = protectInit
	switch envOr("COALESCE", "on") {
	case "on":
	case "off":
		edge.noCollapse = true
	default:
		log.Fatal("COALESCE must be on or off")
	}
	server := &http.Server{
		Addr:              envOr("LISTEN_ADDR", ":8080"),
		Handler:           edge,
		ReadHeaderTimeout: 5 * time.Second,
	}
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func startupPolicy(policy string) (capacity int, protectInit bool, err error) {
	switch policy {
	case "startup-reserved":
		return startupCacheCapacity, false, nil
	case "startup+init-reserved":
		return startupCacheCapacity, true, nil
	case "lru":
		return 0, false, nil
	default:
		return 0, false, errors.New("CACHE_POLICY must be lru, startup-reserved, or startup+init-reserved")
	}
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func parseOrigin(value string) (*url.URL, error) {
	origin, err := url.Parse(value)
	if err != nil || (origin.Scheme != "http" && origin.Scheme != "https") ||
		origin.Hostname() == "" || origin.User != nil || origin.RawQuery != "" ||
		origin.ForceQuery || origin.Fragment != "" {
		return nil, errors.New("ORIGIN_URL must be an HTTP(S) URL without credentials, query, or fragment")
	}
	return origin, nil
}
