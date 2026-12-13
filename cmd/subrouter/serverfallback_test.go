package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func healthServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_subrouter/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHealthURLForStripsVersionSuffix(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"http://host:31415/v1", "http://host:31415/_subrouter/health"},
		{"http://host:31415", "http://host:31415/_subrouter/health"},
		{"https://subrouter.cmux.dev/v1/", "https://subrouter.cmux.dev/_subrouter/health"},
	} {
		got, err := healthURLFor(tc.in)
		if err != nil {
			t.Fatalf("healthURLFor(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("healthURLFor(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSameEndpointTreatsHTTPAndHTTPSAsDifferentOrigins(t *testing.T) {
	if sameEndpoint(
		"http://127.0.0.1:31415/v1",
		"https://127.0.0.1:31415/v1",
	) {
		t.Fatal("HTTP and HTTPS endpoints were treated as the same origin")
	}
}

func TestHealthURLForRejectsRelative(t *testing.T) {
	if _, err := healthURLFor("router-host:31415"); err == nil {
		t.Fatal("expected error for non-absolute base URL")
	}
	if _, err := healthURLFor("   "); err == nil {
		t.Fatal("expected error for empty base URL")
	}
}

func TestServerHealthy(t *testing.T) {
	ok := healthServer(t, http.StatusOK)
	if !serverHealthy(context.Background(), fallbackHTTPClient(), ok.URL+"/v1") {
		t.Fatal("healthy server reported unhealthy")
	}

	bad := healthServer(t, http.StatusInternalServerError)
	if serverHealthy(context.Background(), fallbackHTTPClient(), bad.URL+"/v1") {
		t.Fatal("500 reported healthy")
	}

	// A closed listener stands in for an unreachable host.
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	if serverHealthy(context.Background(), fallbackHTTPClient(), deadURL+"/v1") {
		t.Fatal("closed server reported healthy")
	}
}
