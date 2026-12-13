package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
	"oddparts.dev/subrouter/session"
)

func TestV2CompatBedrockUsesFixedNativeOperations(t *testing.T) {
	var paths []string
	rt := bedrockRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		if req.Header.Get("X-Api-Key") != "" || req.Header.Get("X-Subrouter-Private") != "" {
			t.Error("client credentials reached Bedrock")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
	})
	s := Server{Bedrock: &BedrockConfig{
		Regions:      []string{"us-east-1"},
		GatewayToken: "gateway-only",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
		}),
		Transport: rt,
	}}
	for _, operation := range []string{"invoke", "invoke-with-response-stream"} {
		r := httptest.NewRequest(http.MethodPost, v2BedrockNativePrefix+"us.anthropic.claude-fable-5/"+operation, strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer local-only")
		r.Header.Set("X-Api-Key", "gateway-only")
		r.Header.Set("X-Subrouter-Private", "client-only")
		r.SetPathValue("model", "us.anthropic.claude-fable-5")
		w := httptest.NewRecorder()
		s.v2Compat(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%q", operation, w.Code, w.Body.String())
		}
	}
	want := []string{
		"/model/us.anthropic.claude-fable-5/invoke",
		"/model/us.anthropic.claude-fable-5/invoke-with-response-stream",
	}
	if len(paths) != len(want) {
		t.Fatalf("forwarded paths=%v, want %v", paths, want)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Errorf("forwarded path[%d]=%q, want %q", i, paths[i], want[i])
		}
	}
}

func TestV2CompatBedrockRequiresLocalAndGatewayCredentials(t *testing.T) {
	var calls int
	rt := bedrockRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Header.Get("X-Api-Key") != "" || req.Header.Get("X-Subrouter-Private") != "" {
			t.Error("client credentials reached Bedrock")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
	})
	h := (Server{
		LocalProxyToken: "local-only",
		Bedrock:         &BedrockConfig{Regions: []string{"us-east-1"}, Credentials: staticBedrockCreds(), GatewayToken: "gateway-only", Transport: rt},
	}).Handler()
	request := func(includeGatewayToken bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, v2Base+"/p/bedrock/native/model/model-a/invoke", strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer local-only")
		r.Header.Set("X-Subrouter-Private", "caller-control")
		if includeGatewayToken {
			r.Header.Set("X-Api-Key", "gateway-only")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if denied := request(false); denied.Code != http.StatusUnauthorized || calls != 0 {
		t.Fatalf("missing gateway token: status=%d calls=%d", denied.Code, calls)
	}
	if accepted := request(true); accepted.Code != http.StatusOK || calls != 1 {
		t.Fatalf("valid dual auth: status=%d calls=%d body=%q", accepted.Code, calls, accepted.Body.String())
	}
}

func TestV2CompatBedrockRejectsUnlistedPathsAndMismatchedModels(t *testing.T) {
	var calls int
	rt := bedrockRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
	})
	s := Server{Bedrock: &BedrockConfig{
		Regions:     []string{"us-east-1"},
		Credentials: staticBedrockCreds(),
		Transport:   rt,
	}}
	for _, tc := range []struct {
		path  string
		model string
	}{
		{v2BedrockNativePrefix + "model-a/invoke/extra", "model-a"},
		{v2BedrockNativePrefix + "model-a/invoke", "model-b"},
		{v2BedrockNativePrefix + "../invoke", ".."},
		{v2BedrockNativePrefix + "model-a/arbitrary", "model-a"},
	} {
		r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{}`))
		r.SetPathValue("model", tc.model)
		w := httptest.NewRecorder()
		s.v2Compat(w, r)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s status=%d, want 404", tc.path, w.Code)
		}
	}
	if calls != 0 {
		t.Fatalf("forwarded %d rejected requests", calls)
	}
}

func TestV2CompatBedrockPreservesLegacyAccessBoundary(t *testing.T) {
	s := Server{RequireSessionLease: true, Bedrock: &BedrockConfig{}}
	r := httptest.NewRequest(http.MethodPost, v2BedrockNativePrefix+"model-a/invoke", strings.NewReader(`{}`))
	r.SetPathValue("model", "model-a")
	w := httptest.NewRecorder()
	s.v2Compat(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want route unavailable under required leases", w.Code)
	}
}

func TestV2CompatRejectsSessionLeaseOnDedicatedTransports(t *testing.T) {
	var calls int
	rt := bedrockRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
	})
	s := Server{Bedrock: &BedrockConfig{Regions: []string{"us-east-1"}, Credentials: staticBedrockCreds(), Transport: rt}}
	for _, path := range []string{
		v2BedrockNativePrefix + "model-a/invoke",
		v2Base + "/p/antigravity/native/v1internal:generateContent",
	} {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		r.Header.Set("X-Subrouter-Lease", "presented")
		r.SetPathValue("model", "model-a")
		w := httptest.NewRecorder()
		s.v2Compat(w, r)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s status=%d, want 403", path, w.Code)
		}
	}
	if calls != 0 {
		t.Fatalf("forwarded %d requests with a presented lease", calls)
	}
}

func TestV2CompatRejectsUnknownVendorOperations(t *testing.T) {
	s := Server{}
	for _, path := range []string{
		v2Base + "/p/antigravity/native/v1internal:loadCodeAssist",
		v2Base + "/p/antigravity/native/v1internal:generateContent/extra",
		v2Base + "/p/bedrock/native/model/model-a/unknown",
		v2Base + "/c/claude-code/v1/unknown",
	} {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		r.SetPathValue("model", "model-a")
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
