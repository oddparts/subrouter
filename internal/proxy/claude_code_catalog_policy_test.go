package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/session"
)

func ccCatalogRequest(h http.Handler) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "http://subrouter.local/claude-code/v1/models", nil)
	r.Header.Set("Anthropic-Version", "2023-06-01")
	r.Header.Set("X-Subrouter-Agent", "claude")
	r.Header.Set("User-Agent", "claude-code/2.1.332")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestCCDiscoveryColdCallersShareAllCatalogs(t *testing.T) {
	var claude, kimi, deepseek atomic.Int32
	delayed := func(counter *atomic.Int32, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			counter.Add(1)
			select {
			case <-time.After(100 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			jsonHandler(body)(w, r)
		}
	}
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models":   delayed(&claude, `{"data":[{"id":"claude-haiku-4-5"}]}`),
		"/kimi/v1/models":     delayed(&kimi, `{"data":[{"id":"k3"}]}`),
		"/deepseek/v1/models": delayed(&deepseek, `{"data":[{"id":"deepseek-v4"}]}`),
	})
	h := ccTestServer(t, up)
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 24)
	var wg sync.WaitGroup
	for range 24 {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; results <- ccCatalogRequest(h) }()
	}
	close(start)
	wg.Wait()
	close(results)
	for got := range results {
		if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "claude-sr.kimi.k3") || !strings.Contains(got.Body.String(), "claude-sr.deepseek.deepseek-v4") {
			t.Errorf("first cold discovery: %d %s", got.Code, got.Body.String())
		}
	}
	for name, count := range map[string]int32{"claude": claude.Load(), "kimi": kimi.Load(), "deepseek": deepseek.Load()} {
		if count != 1 {
			t.Errorf("%s catalog requests=%d, want one shared cold flight", name, count)
		}
	}
}

func TestCCDiscoveryFirstCallReturnsReadyRoutesBeforeSlowClaude(t *testing.T) {
	unblock := make(chan struct{})
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models": func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-unblock:
			case <-r.Context().Done():
				return
			}
			jsonHandler(`{"data":[{"id":"claude-haiku-4-5"}]}`)(w, r)
		},
		"/kimi/v1/models":     jsonHandler(`{"data":[{"id":"k3"}]}`),
		"/deepseek/v1/models": jsonHandler(`{"data":[{"id":"deepseek-v4"}]}`),
	})
	h := ccTestServer(t, up)
	// Release the slow provider before the helper's background-work cleanup.
	t.Cleanup(func() { close(unblock) })
	before := time.Now()
	got := ccCatalogRequest(h)
	if elapsed := time.Since(before); elapsed > 2250*time.Millisecond {
		t.Errorf("cold discovery took %s, want <=2.25s", elapsed)
	}
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "claude-sr.kimi.k3") {
		t.Fatalf("first response lost ready routes: %d %s", got.Code, got.Body.String())
	}
}

func TestCCCatalogAuthorityScopesFactsAndSessions(t *testing.T) {
	s := Server{claudeCode: newClaudeCodeState(), Accounts: []accounts.Account{{ID: "a", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "fake-a"}}}
	first := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	first.Header.Set("X-Subrouter-Account-ID", "a")
	a := s.claudeCodeScope(first)
	a.setMain("same-session", "claude-sr.openai.gpt-example")
	a.learn("claude-sr.openai.gpt-example", func(f *claudeCodeFacts) { f.Window = 123 })
	second := first.Clone(context.Background())
	second.Header = first.Header.Clone()
	second.Header.Set("X-Subrouter-Account-ID", "b")
	b := s.claudeCodeScope(second)
	if a == b || b.mainModel("same-session") != "" || b.known("claude-sr.openai.gpt-example") {
		t.Fatal("account selectors shared learned model/session state")
	}
	s.Accounts = nil
	if next := s.claudeCodeScope(first); next == a || next.known("claude-sr.openai.gpt-example") {
		t.Fatal("account removal retained catalog authority")
	}
}

func TestCCRoutesDeclareOpenAIBackendModes(t *testing.T) {
	s := Server{Accounts: []accounts.Account{{ID: "key", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey}}}
	routes := s.claudeCodeRoutes(context.Background())
	if len(routes) != 1 || routes[0].Name != "openai" || routes[0].AuthMode != accounts.AuthModeAPIKey || routes[0].AccountProvider != accounts.ProviderCodex {
		t.Fatalf("API-only routes=%+v", routes)
	}
	s.Accounts = append(s.Accounts, accounts.Account{ID: "oauth", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth})
	routes = s.claudeCodeRoutes(context.Background())
	if len(routes) != 2 || routes[0].Name != "codex" || routes[0].AuthMode != accounts.AuthModeOAuth {
		t.Fatalf("mixed routes=%+v", routes)
	}
	request := claudeCodeBackendRequest(httptest.NewRequest(http.MethodGet, "/v1/models", nil), routes[1])
	if got := claudeCodeBackendMode(request.Context()); got != accounts.AuthModeAPIKey {
		t.Fatalf("backend mode=%s", got)
	}
}

func TestCCCatalogDoesNotStartFlightsDuringRetirement(t *testing.T) {
	lifecycle := NewLifecycle()
	lifecycle.Drain()
	s := Server{Lifecycle: lifecycle, claudeCode: newClaudeCodeState()}
	called := false
	flight := s.startClaudeCodeFlight(httptest.NewRequest(http.MethodGet, "/v1/models", nil), [32]byte{}, func(*http.Request, *claudeCodeCatalogFlight) { called = true })
	if flight != nil || called || lifecycle.ActiveProxyRequests() != 0 {
		t.Fatal("retiring generation started catalog work")
	}
}

func TestCCCatalogAuthoritativeRemovalDropsLastGood(t *testing.T) {
	ttl := claudeCodeListTTL
	claudeCodeListTTL = 0
	t.Cleanup(func() { claudeCodeListTTL = ttl })
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var removed atomic.Bool
			up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
				"/claude/v1/models": jsonHandler(`{"data":[{"id":"claude-haiku-4-5"}]}`),
				"/kimi/v1/models": func(w http.ResponseWriter, r *http.Request) {
					if removed.Load() {
						if status == http.StatusOK {
							jsonHandler(`{"data":[]}`)(w, r)
						} else {
							http.Error(w, "model access removed", status)
						}
						return
					}
					jsonHandler(`{"data":[{"id":"k3"}]}`)(w, r)
				},
			})
			h := ccTestServer(t, up)
			if first := ccCatalogRequest(h); !strings.Contains(first.Body.String(), "claude-sr.kimi.k3") {
				t.Fatalf("cold catalog missing Kimi: %s", first.Body.String())
			}
			removed.Store(true)
			ccCatalogRequest(h)
			claudeCodeBackground.Wait()
			if after := ccCatalogRequest(h); strings.Contains(after.Body.String(), "claude-sr.kimi.k3") {
				t.Fatalf("authoritatively removed model retained: %s", after.Body.String())
			}
		})
	}
}

func TestCCCatalogFailedFlightBackoff(t *testing.T) {
	s := Server{claudeCode: newClaudeCodeState(), Lifecycle: NewLifecycle()}
	t.Cleanup(claudeCodeBackground.Wait)
	request := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	var calls atomic.Int32
	work := func(*http.Request, *claudeCodeCatalogFlight) { calls.Add(1) }
	first := s.startClaudeCodeFlight(request, [32]byte{}, work)
	<-first.done
	second := s.startClaudeCodeFlight(request, [32]byte{}, work)
	if first != second || calls.Load() != 1 {
		t.Fatal("failed cold flight was repeated without backoff")
	}
}

func TestCCDiscoveryNoCatalogAnswerIsAnExplicitFailure(t *testing.T) {
	unblock := make(chan struct{})
	blocked := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models": blocked, "/kimi/v1/models": blocked, "/deepseek/v1/models": blocked,
	})
	h := ccTestServer(t, up)
	t.Cleanup(func() { close(unblock) })
	before := time.Now()
	got := ccCatalogRequest(h)
	if elapsed := time.Since(before); elapsed > 2250*time.Millisecond {
		t.Errorf("unavailable discovery took %s, want <=2.25s", elapsed)
	}
	if got.Code != http.StatusServiceUnavailable || !strings.Contains(got.Body.String(), "model discovery did not complete") {
		t.Fatalf("unknown cold catalogs became success: %d %s", got.Code, got.Body.String())
	}
}

func TestCCOpenAIPlatformFirstDiscoveryUsesDeclaredBackend(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		name := "API-only"
		if mixed {
			name = "mixed"
		}
		t.Run(name, func(t *testing.T) {
			var apiHits, oauthHits atomic.Int32
			up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
				"/api/v1/models": func(w http.ResponseWriter, r *http.Request) {
					apiHits.Add(1)
					if r.Header.Get("Authorization") != "Bearer fake-api" {
						t.Error("Platform catalog received a non-API credential")
					}
					if r.URL.RawQuery != "" {
						t.Error("Platform catalog received Codex client-version query")
					}
					jsonHandler(`{"data":[{"id":"gpt-platform-test"}]}`)(w, r)
				},
				"/oauth/models": func(w http.ResponseWriter, r *http.Request) {
					oauthHits.Add(1)
					if r.Header.Get("Authorization") != "Bearer fake-oauth" {
						t.Error("Codex catalog received a non-OAuth credential")
					}
					jsonHandler(`{"models":[{"slug":"gpt-codex-test"}]}`)(w, r)
				},
			})
			store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(claudeCodeBackground.Wait)
			accountsForTest := []accounts.Account{{ID: "apikey:paid", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "fake-api"}}
			if mixed {
				accountsForTest = append(accountsForTest, accounts.Account{ID: "oauth", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fake-oauth"})
			}
			h := Server{Accounts: accountsForTest, APIUpstream: up.url(t, "/api"), CodexUpstream: up.url(t, "/oauth"), Sessions: store, MaxBodyBytes: 1 << 20}.Handler()
			got := ccCatalogRequest(h)
			if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "claude-sr.openai.gpt-platform-test") {
				t.Fatalf("first Platform discovery: %d %s", got.Code, got.Body.String())
			}
			if apiHits.Load() != 1 {
				t.Errorf("Platform catalog calls=%d, want1", apiHits.Load())
			}
			if mixed && (oauthHits.Load() != 1 || !strings.Contains(got.Body.String(), "claude-sr.codex.gpt-codex-test")) {
				t.Fatalf("mixed backend discovery missing OAuth: %s", got.Body.String())
			}
			if !mixed && oauthHits.Load() != 0 {
				t.Errorf("API-only discovery contacted OAuth backend")
			}
		})
	}
}

func TestCCDiscoveryAfterHoursIdleReturnsCachedMetadataBeforeRefresh(t *testing.T) {
	var blockRefresh, removed atomic.Bool
	unblock := make(chan struct{})
	var release sync.Once
	handler := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if blockRefresh.Load() {
				select {
				case <-unblock:
				case <-r.Context().Done():
					return
				}
			}
			if removed.Load() {
				http.Error(w, "model access removed", http.StatusForbidden)
				return
			}
			jsonHandler(body)(w, r)
		}
	}
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models": handler(`{"data":[{"id":"claude-haiku-4-5"}]}`),
		"/kimi/v1/models":   handler(`{"data":[{"id":"k3"}]}`),
	})
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(claudeCodeBackground.Wait)
	t.Cleanup(func() { release.Do(func() { close(unblock) }) })
	state := newClaudeCodeState()
	h := Server{
		claudeCode: state, ClaudeUpstream: up.url(t, "/claude"), KimiUpstream: up.url(t, "/kimi"), Sessions: store, MaxBodyBytes: 1 << 20,
		Accounts: []accounts.Account{
			{ID: "claude", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fake-claude"},
			{ID: "kimi", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "fake-kimi"},
		},
	}.Handler()
	first := ccCatalogRequest(h)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "claude-sr.kimi.k3") {
		t.Fatalf("initial metadata: %d %s", first.Code, first.Body.String())
	}
	// Advance only metadata age. No quota observation is created or retained here.
	idleSince := time.Now().Add(-4 * time.Hour)
	state.mu.Lock()
	scopes := []*claudeCodeState{state}
	for _, scoped := range state.scopes {
		scopes = append(scopes, scoped)
	}
	state.mu.Unlock()
	for _, scoped := range scopes {
		scoped.mu.Lock()
		for key, cached := range scoped.pages {
			cached.fetched, cached.expires = idleSince, idleSince
			scoped.pages[key] = cached
		}
		for key, cached := range scoped.lists {
			cached.fetched, cached.expires = idleSince, idleSince
			for route := range cached.routeFetched {
				cached.routeFetched[route] = idleSince
			}
			scoped.lists[key] = cached
		}
		scoped.mu.Unlock()
	}
	blockRefresh.Store(true)
	before := time.Now()
	afterIdle := ccCatalogRequest(h)
	if elapsed := time.Since(before); elapsed > 2250*time.Millisecond {
		t.Errorf("first discovery after idle took %s, want <=2.25s", elapsed)
	}
	if afterIdle.Code != http.StatusOK || !strings.Contains(afterIdle.Body.String(), "claude-sr.kimi.k3") || !strings.Contains(afterIdle.Body.String(), "claude-haiku-4-5") {
		t.Fatalf("hours-idle metadata was lost behind blocked refresh: %d %s", afterIdle.Code, afterIdle.Body.String())
	}
	removed.Store(true)
	release.Do(func() { close(unblock) })
	claudeCodeBackground.Wait()
	afterRemoval := ccCatalogRequest(h)
	if strings.Contains(afterRemoval.Body.String(), "claude-sr.kimi.k3") || strings.Contains(afterRemoval.Body.String(), "claude-haiku-4-5") {
		t.Fatalf("authoritative refusal retained idle metadata: %d %s", afterRemoval.Code, afterRemoval.Body.String())
	}
}
