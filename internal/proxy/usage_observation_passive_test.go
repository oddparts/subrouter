package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

func TestUsageStatusColdSnapshotDoesNotPollUpstream(t *testing.T) {
	var calls atomic.Int32
	ref := cacheTestAccountRef(t, proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return usageOKResponse(), nil
	}))
	loaded, err := ref.claudeStore.ListAccounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ref.accounts = loaded
	handler := (Server{AccountRef: ref}).Handler()
	for _, path := range []string{"/_subrouter/usage-status", "/_subrouter/usage-status?snapshot=1"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s returned %d", path, response.Code)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("provider requests = %d, want 0", got)
	}
}

func TestColdModelDiscoveryDoesNotPollQuota(t *testing.T) {
	var quota, catalog atomic.Int32
	transport := proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/models") {
			catalog.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"claude-sonnet-fixture"}]}`)), Request: req,
			}, nil
		}
		quota.Add(1)
		return usageOKResponse(), nil
	})
	ref := cacheTestAccountRef(t, transport)
	loaded, err := ref.claudeStore.ListAccounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ref.accounts = loaded
	scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	scheduler.SetUpdatedAt(time.Time{})
	handler := (Server{
		AccountRef: ref, Transport: transport, ClaudeUpstream: mustParseURL(t, "https://fake.invalid"),
		SchedulerRef: scheduler, Sessions: newSessionStore(t), UsageScoreTTL: time.Minute,
		ScoreAccounts: func(_ context.Context, _ []accounts.Account) ([]selectacct.Score, int) {
			quota.Add(1)
			return []selectacct.Score{{Provider: accounts.ProviderClaude, AccountID: loaded[0].ID, Headroom: 1, ShortHeadroom: 1}}, 1
		},
	}).Handler()
	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	r.Header.Set("X-Subrouter-Agent", "claude")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, r)
	if response.Code != http.StatusOK || catalog.Load() != 1 {
		t.Fatalf("catalog status = %d, upstream catalog requests = %d", response.Code, catalog.Load())
	}
	if got := quota.Load(); got != 0 {
		t.Fatalf("quota requests = %d, want 0", got)
	}
}
