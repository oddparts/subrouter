package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCodexRetryableCapacityResponse(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
		convert     bool
	}{
		{
			name:        "sse capacity",
			status:      http.StatusOK,
			contentType: "text/event-stream",
			body:        "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_is_overloaded\"}}}\n\n",
			convert:     true,
		},
		{
			name:        "json capacity",
			status:      http.StatusBadGateway,
			contentType: "application/json",
			body:        `{"error":{"code":"server_is_overloaded"}}`,
			convert:     true,
		},
		{
			name:        "generic server error",
			status:      http.StatusBadGateway,
			contentType: "application/json",
			body:        `{"error":{"code":"server_error"}}`,
		},
		{
			name:        "capacity after output",
			status:      http.StatusOK,
			contentType: "text/event-stream",
			body:        "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_is_overloaded\"}}}\n\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := &http.Response{
				StatusCode: test.status,
				Header:     http.Header{"Content-Type": []string{test.contentType}},
				Body:       io.NopCloser(strings.NewReader(test.body)),
			}
			response, converted := codexRetryableCapacityResponse(response)
			if converted != test.convert {
				t.Fatalf("converted = %t, want %t", converted, test.convert)
			}
			if !test.convert {
				if response.StatusCode != test.status {
					t.Fatalf("status = %d, want %d", response.StatusCode, test.status)
				}
				return
			}
			if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Retry-After") != "1" {
				t.Fatalf("response = %#v, want retryable 503", response)
			}
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != codexRetryableCapacityBody || strings.Contains(string(body), "server_is_overloaded") {
				t.Fatalf("body = %q, want the retryable capacity body", body)
			}
		})
	}
}

func failingCodexPool(t *testing.T, calls *atomic.Int32) *url.URL {
	t.Helper()
	pool := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeCodexOverloaded(w)
	}))
	t.Cleanup(pool.Close)
	parsed, err := url.Parse(pool.URL)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestCodexCapacityFinalResponseRequiresRetryableOptIn(t *testing.T) {
	pools := atomic.Int32{}
	poolURL := failingCodexPool(t, &pools)
	server := codexOverloadServer(t, poolURL, 1, true)
	server.CodexOverloadFailover.RetryBudget = 25 * time.Millisecond
	fastCapacityGaps(server.CodexOverloadFailover, 5*time.Millisecond)
	proxy := httptest.NewServer(server.Handler())
	defer proxy.Close()

	request, err := http.NewRequest(http.MethodPost, proxy.URL+"/responses", strings.NewReader(`{"model":"gpt-6-astra","input":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "server_is_overloaded") || strings.Contains(string(body), "subrouter_capacity_retry") {
		t.Fatalf("status=%d body=%s, want the legacy capacity response without opt-in", response.StatusCode, body)
	}
}
