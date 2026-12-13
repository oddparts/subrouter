package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// localFallbackBaseURL matches the default listener of serve.
const localFallbackBaseURL = "http://127.0.0.1:31415/v1"

// fallbackProbeTimeout bounds each health probe. A host that has exhausted its
// kernel socket buffers drops SYNs instead of refusing them, so an unbounded
// dial hangs the agent launch indefinitely rather than failing over.
const fallbackProbeTimeout = 1500 * time.Millisecond

// healthURLFor derives the health endpoint from a Subrouter base URL. Base URLs
// carry an optional /v1 suffix for OpenAI-compatible clients, while the health
// route is served at the origin.
func healthURLFor(baseURL string) (string, error) {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return "", fmt.Errorf("empty base URL")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("base URL %q is not absolute", baseURL)
	}
	parsed.Path = "/_subrouter/health"
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}

// sameEndpoint reports whether two base URLs address the same origin, so a
// server that is already local is never "failed over" onto itself.
func sameEndpoint(a, b string) bool {
	parsedA, errA := url.Parse(strings.TrimSpace(a))
	parsedB, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(parsedA.Scheme, parsedB.Scheme) &&
		strings.EqualFold(parsedA.Host, parsedB.Host)
}

func loopbackEndpoint(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" {
		return false
	}
	return isLoopbackServerHost(parsed.Hostname())
}

func isLoopbackServerHost(host string) bool {
	host = strings.TrimSuffix(strings.TrimSpace(host), ".")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// serverHealthy reports whether a Subrouter server answers its health probe.
func serverHealthy(ctx context.Context, client *http.Client, baseURL string) bool {
	healthy, _ := probeServerHealth(ctx, client, baseURL)
	return healthy
}

// probeServerHealth probes a Subrouter server once. restarting reports a
// failure that a restarting server produces: a refused connection while the
// listener is closed, or 502/503 while the upstream worker is unavailable.
// Timeouts and other errors are not treated as restarts, so a wedged host
// still fails fast.
func probeServerHealth(ctx context.Context, client *http.Client, baseURL string) (healthy bool, restarting bool) {
	healthURL, err := healthURLFor(baseURL)
	if err != nil {
		return false, false
	}
	probeCtx, cancel := context.WithTimeout(ctx, fallbackProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, healthURL, nil)
	if err != nil {
		return false, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, connectionRefused(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	switch resp.StatusCode {
	case http.StatusOK:
		return true, false
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return false, true
	default:
		return false, false
	}
}

// windowsConnectionRefused is WSAECONNREFUSED. Go reports a refused dial on
// Windows with that Winsock errno, not the invented syscall.ECONNREFUSED.
const windowsConnectionRefused = syscall.Errno(10061)

func connectionRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, windowsConnectionRefused)
}

// localBaseURL resolves the address of a local serve process.
func localBaseURL() string {
	if override := strings.TrimSpace(os.Getenv("SUBROUTER_LOCAL_BASE_URL")); override != "" {
		return override
	}
	return localFallbackBaseURL
}

// fallbackHTTPClient is the probe client. It deliberately does not follow
// redirects and keeps no idle connections, so a probe never wedges a later call.
func fallbackHTTPClient() *http.Client {
	return &http.Client{
		Timeout: fallbackProbeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
