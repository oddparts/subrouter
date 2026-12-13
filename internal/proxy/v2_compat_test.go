package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
	"oddparts.dev/subrouter/session"
)

func TestV2CompatRejectsUnknownVendorOperations(t *testing.T) {
	s := Server{}
	for _, path := range []string{
		v2Base + "/p/antigravity/native/v1internal:loadCodeAssist",
		v2Base + "/p/antigravity/native/v1internal:generateContent/extra",
		v2Base + "/c/claude-code/v1/unknown",
	} {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		w := httptest.NewRecorder()
		s.v2Compat(w, r)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s status=%d, want 404", path, w.Code)
		}
	}
}

func TestV2CompatClaudeCodeAliasesExistingCompatibilityGateway(t *testing.T) {
	var upstreamPath string
	transport := proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		upstreamPath = req.URL.Path
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":[{"type":"model","id":"claude-haiku-4-5"}]}`))}, nil
	})
	account := accounts.Account{ID: "claude", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "upstream-key"}
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(claudeCodeBackground.Wait)
	h := Server{
		Accounts:       []accounts.Account{account},
		ClaudeUpstream: mustParseURL(t, "https://claude.invalid/claude"),
		Sessions:       store,
		SchedulerRef:   selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		Transport:      transport,
		MaxBodyBytes:   1 << 20,
	}.Handler()
	r := httptest.NewRequest(http.MethodGet, v2Base+"/c/claude-code/v1/models", nil)
	r.Header.Set("Anthropic-Version", "2023-06-01")
	r.Header.Set("X-Subrouter-Agent", "claude")
	r.Header.Set("User-Agent", "claude-code/2.1.332")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "claude-haiku-4-5") {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if upstreamPath != "/claude/v1/models" {
		t.Fatalf("upstream path=%q, want /claude/v1/models", upstreamPath)
	}
	if got := w.Header().Get("X-Subrouter-Claude-Code-Compatibility"); got != claudeCodeTestedClientVersion {
		t.Fatalf("compatibility header=%q, want %q", got, claudeCodeTestedClientVersion)
	}
}

func TestV2CompatAntigravityAliasesOnlyAdvertisedNativeOperations(t *testing.T) {
	var paths []string
	var outboundHeaders []http.Header
	transport := proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		outboundHeaders = append(outboundHeaders, req.Header.Clone())
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
	})
	account := accounts.Account{ID: "agy:test", Provider: accounts.ProviderAntigravity, AuthMode: accounts.AuthModeOAuth, Token: "upstream-token"}
	sessions, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Put("antigravity", "session", account.ID, ""); err != nil {
		t.Fatal(err)
	}
	h := Server{
		AccountRef:          NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{account}, nil),
		Sessions:            sessions,
		SchedulerRef:        selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		AntigravityUpstream: mustParseURL(t, "https://agy.invalid"),
		MaxBodyBytes:        1 << 20,
		Transport:           transport,
		LocalProxyToken:     "local-only",
	}.Handler()
	for _, operation := range []string{"generateContent", "streamGenerateContent"} {
		r := httptest.NewRequest(http.MethodPost, v2Base+"/p/antigravity/native/v1internal:"+operation, strings.NewReader(`{"request":{"contents":[]}}`))
		r.Header.Set("Authorization", "Bearer local-only")
		r.Header.Set("X-Api-Key", "client-only")
		r.Header.Set("X-Subrouter-Private", "client-only")
		r.Header.Set("X-Subrouter-Agent", "antigravity")
		r.Header.Set("X-Subrouter-Session", "session")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%q", operation, w.Code, w.Body.String())
		}
	}
	want := []string{"/v1internal:generateContent", "/v1internal:streamGenerateContent"}
	if len(paths) != len(want) {
		t.Fatalf("upstream paths=%v, want %v", paths, want)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Errorf("upstream path[%d]=%q, want %q", i, paths[i], want[i])
		}
		if got := outboundHeaders[i].Get("Authorization"); got != "Bearer upstream-token" {
			t.Errorf("upstream Authorization[%d]=%q, want account credential", i, got)
		}
		if got := outboundHeaders[i].Get("X-Api-Key"); got != "" {
			t.Errorf("upstream X-Api-Key[%d]=%q, want stripped", i, got)
		}
		if got := outboundHeaders[i].Get("X-Subrouter-Private"); got != "" {
			t.Errorf("upstream X-Subrouter-Private[%d]=%q, want stripped", i, got)
		}
	}
}
