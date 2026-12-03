package proxy

import (
	"context"
	"fmt"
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

func TestClaudeCodeCatalogDoesNotCollectQuota(t *testing.T) {
	var quota, catalog atomic.Int32
	rt := proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "usage") {
			quota.Add(1)
			response := usageOKResponse()
			response.Request = r
			return response, nil
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
			catalog.Add(1)
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-test"}]}`)), Request: r}, nil
		}
		return nil, fmt.Errorf("unexpected fake request %s %s", r.Method, r.URL.Path)
	})
	account := accounts.Account{ID: "oauth", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fake-catalog-oauth", AccountID: "chatgpt-fake"}
	ref := &AccountRef{store: accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true}, accounts: []accounts.Account{account}, client: &http.Client{Transport: rt}}
	joinCCFixtureHealthWrites(t, ref)
	scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{{Provider: account.Provider, AccountID: account.ID, Headroom: 1, ShortHeadroom: 1}}))
	scheduler.SetUpdatedAt(time.Time{})
	h := Server{AccountRef: ref, Transport: rt, CodexUpstream: mustParseURL(t, "https://fake.invalid/backend-api/codex"), ClaudeUpstream: mustParseURL(t, "https://fake.invalid/claude"), Sessions: newSessionStore(t), SchedulerRef: scheduler, UsageScoreTTL: time.Minute, RefreshAccountFn: func(_ context.Context, a accounts.Account) (accounts.Account, error) { return a, nil }}.Handler()
	t.Cleanup(claudeCodeBackground.Wait)
	r := httptest.NewRequest("GET", "http://subrouter.local/claude-code/v1/models", nil)
	r.Header.Set("User-Agent", "claude-code/2.1.332")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "claude-sr.codex.gpt-test") {
		t.Fatalf("discovery did not complete: status=%d catalog=%d quota=%d", w.Code, catalog.Load(), quota.Load())
	}
	if quota.Load() != 0 {
		t.Fatalf("cold model discovery performed %d optional quota reads (catalog=%d)", quota.Load(), catalog.Load())
	}
}

func TestModelMetadataIntentFollowsNormalizedOperation(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{"GET", "/models", true}, {"HEAD", "/v1/models/", true}, {"GET", "/kimi/v1/models", true},
		{"GET", "/qwen-oauth/models", true}, {"GET", "/antigravity/v1/models", true},
		{"GET", "/backend-api/codex/models", true}, {"POST", "/v1/models", false},
		{"GET", "/v1/models/model-1", false}, {"GET", "/unknown/v1/models", false},
	} {
		r := withModelMetadataIntent(httptest.NewRequest(tc.method, tc.path, nil))
		if got := modelMetadataIntent(r.Context()); got != tc.want {
			t.Fatalf("%s %s metadata=%t", tc.method, tc.path, got)
		}
		if tc.want {
			post := r.Clone(r.Context())
			post.Method = "POST"
			if modelMetadataIntent(withModelMetadataIntent(post).Context()) {
				t.Fatalf("metadata intent leaked to POST %s", tc.path)
			}
		}
	}
}

func TestModelMetadataSelectionIgnoresQuotaAndKeepsCredentialExclusions(t *testing.T) {
	good := accounts.Account{ID: "good", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fake-good"}
	bad := accounts.Account{ID: "bad", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fake-bad"}
	scheduler := selectacct.NewScheduler([]selectacct.Score{
		{Provider: good.Provider, AccountID: good.ID, Headroom: 0, ShortHeadroom: 0, WeeklyHeadroom: 0},
		{Provider: bad.Provider, AccountID: bad.ID, Headroom: 0, ShortHeadroom: 0, CredentialUnavailable: true},
	})
	h := Server{Scheduler: scheduler, Accounts: []accounts.Account{good, bad}, Sessions: newSessionStore(t), ClaudeUpstream: mustParseURL(t, "https://fake.invalid/claude"), Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/models") {
			return nil, fmt.Errorf("unexpected metadata request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer fake-good" {
			t.Errorf("metadata selected unavailable credential")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"claude-sonnet-5-5"}]}`)), Request: r}, nil
	})}.Handler()
	r := httptest.NewRequest("GET", "/claude-code/v1/models", nil)
	r.Header.Set("X-Subrouter-Agent", "claude")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("quota held metadata: status=%d body=%s", w.Code, w.Body.String())
	}
}
