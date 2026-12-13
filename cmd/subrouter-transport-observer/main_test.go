package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestObserverRecordsActualHTTPAndWebSocketHandshakesWithoutHeaderValues(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	var events bytes.Buffer
	handler := newObserverHandler(upstreamURL, &events)

	httpRequest := httptest.NewRequest(http.MethodPost, "http://observer/v1/responses", strings.NewReader("request body"))
	httpRequest.Header.Set("Authorization", "Bearer must-not-appear")
	handler.ServeHTTP(httptest.NewRecorder(), httpRequest)

	websocketRequest := httptest.NewRequest(http.MethodGet, "http://observer/v1/responses", nil)
	websocketRequest.Header.Set("Connection", "Upgrade")
	websocketRequest.Header.Set("Upgrade", "websocket")
	websocketRequest.Header.Set("Authorization", "Bearer must-not-appear")
	handler.ServeHTTP(httptest.NewRecorder(), websocketRequest)

	got := events.String()
	for _, want := range []string{
		`"transport":"http"`,
		`"transport":"websocket"`,
		`"method":"POST"`,
		`"method":"GET"`,
		`"path":"/v1/responses"`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("observer events missing %q:\n%s", want, got)
		}
	}
	for _, secret := range []string{"must-not-appear", "request body", "Authorization"} {
		if strings.Contains(got, secret) {
			t.Fatalf("observer events leaked %q:\n%s", secret, got)
		}
	}
}

func TestObserverRecordsResponseStatusWithoutBodyContent(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	var events bytes.Buffer
	handler := newObserverHandler(upstreamURL, &events)
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "http://observer/v1/responses", nil))

	statusRecorded := false
	decoder := json.NewDecoder(&events)
	for decoder.More() {
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["kind"] == "response_status" && event["status_code"] == float64(http.StatusServiceUnavailable) {
			statusRecorded = true
		}
	}
	if !statusRecorded {
		t.Fatalf("response status missing from observer evidence:\n%s", events.String())
	}
	if strings.Contains(events.String(), "body") {
		t.Fatal("observer evidence recorded response body content")
	}
}

func TestObserverRecordsFinalResponseStatusAfterInformationalStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("response-body-must-not-appear"))
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	var events bytes.Buffer
	handler := newObserverHandler(upstreamURL, &events)
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "http://observer/v1/responses", nil))

	var statuses []int
	decoder := json.NewDecoder(&events)
	for decoder.More() {
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["kind"] == "response_status" {
			statuses = append(statuses, int(event["status_code"].(float64)))
		}
	}
	if len(statuses) != 1 || statuses[0] != http.StatusServiceUnavailable {
		t.Fatalf("recorded response statuses = %v, want [%d]\n%s", statuses, http.StatusServiceUnavailable, events.String())
	}
	if strings.Contains(events.String(), "response-body-must-not-appear") {
		t.Fatal("observer evidence recorded response body content")
	}
}

func TestObserverPreservesPublicUpstreamHostAndTenantPath(t *testing.T) {
	var gotHost string
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		gotHost = request.Host
		gotPath = request.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL + "/t/srt_0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}

	handler := newObserverHandler(upstreamURL, &bytes.Buffer{})
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:49152/v1/responses", nil)
	handler.ServeHTTP(httptest.NewRecorder(), request)

	if gotHost != upstreamURL.Host {
		t.Fatalf("upstream Host = %q, want %q", gotHost, upstreamURL.Host)
	}
	if gotPath != "/t/srt_0123456789abcdef0123456789abcdef/v1/responses" {
		t.Fatalf("upstream path = %q", gotPath)
	}
}

func TestValidateObserverUpstreamAcceptsPublicHTTPSOrigin(t *testing.T) {
	for _, rawURL := range []string{
		"http://127.0.0.1:31415",
		"https://staging.sr.cmux.com/t/srt_0123456789abcdef0123456789abcdef",
	} {
		upstream, err := url.Parse(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateObserverUpstream(upstream); err != nil {
			t.Fatalf("validate %s: %v", rawURL, err)
		}
	}

	for _, rawURL := range []string{"file:///tmp/subrouter", "http:///missing-host"} {
		upstream, err := url.Parse(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateObserverUpstream(upstream); err == nil {
			t.Fatalf("validate %s unexpectedly succeeded", rawURL)
		}
	}
}

func TestObserverTemplatesTenantAndLeasePathsAndRecordsOnlyByteMetadata(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)
		_, _ = w.Write([]byte("RESPONSE_BODY_SECRET"))
	}))
	defer upstream.Close()
	parsed, _ := url.Parse(upstream.URL)
	var events strings.Builder
	handler := newObserverHandler(parsed, &events)
	request := httptest.NewRequest(http.MethodPost, "http://observer/t/srt_TENANT_SECRET/_subrouter/leases/LEASE_SECRET/events", strings.NewReader("REQUEST_BODY_SECRET"))
	request.Header.Set("Authorization", "Bearer HEADER_SECRET")
	handler.ServeHTTP(httptest.NewRecorder(), request)
	evidence := events.String()
	for _, required := range []string{`"path":"/_subrouter/leases/:id/events"`, `"kind":"request_chunk"`, `"kind":"response_chunk"`, `"connection_id":"`} {
		if !strings.Contains(evidence, required) {
			t.Fatalf("evidence missing %q:\n%s", required, evidence)
		}
	}
	for _, forbidden := range []string{"srt_TENANT_SECRET", "LEASE_SECRET", "REQUEST_BODY_SECRET", "RESPONSE_BODY_SECRET", "HEADER_SECRET", "Authorization"} {
		if strings.Contains(evidence, forbidden) {
			t.Fatalf("evidence leaked %q:\n%s", forbidden, evidence)
		}
	}
}
