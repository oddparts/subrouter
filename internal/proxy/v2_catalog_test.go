package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

func TestV2PiCatalogPublishesNativeOperationAndModelFacts(t *testing.T) {
	tests := []struct {
		name, wantAPI, wantBase, wantPath string
		route                             claudeCodeRoute
		row                               map[string]any
	}{
		{
			name:     "qwen chat",
			wantAPI:  claudeCodeAPIChat,
			wantBase: "/c/openai",
			wantPath: "/c/openai/chat/completions",
			route:    claudeCodeRoute{Name: "qwen-token", API: claudeCodeAPIChat, AccountProvider: accounts.ProviderQwenToken},
			row:      map[string]any{"id": "qwen4.0-max-preview", "context_length": float64(262144), "max_tokens": float64(131072)},
		},
		{
			name:     "codex responses",
			wantAPI:  claudeCodeAPIResponses,
			wantBase: "/c/openai",
			wantPath: "/c/openai/responses",
			route:    claudeCodeRoute{Name: "codex", API: claudeCodeAPIResponses, Codex: true, AuthMode: accounts.AuthModeOAuth, AccountProvider: accounts.ProviderCodex},
			row:      map[string]any{"id": "gpt-6-test", "context_window": float64(128000), "max_output_tokens": float64(16377), "created_at": "2026-11-01T00:00:00Z"},
		},
		{
			name:     "claude messages",
			wantAPI:  claudeCodeAPIMessages,
			wantBase: "/c/anthropic",
			wantPath: "/c/anthropic/v1/messages",
			route:    claudeCodeRoute{Name: "claude", API: claudeCodeAPIMessages, AccountProvider: accounts.ProviderClaude},
			row:      map[string]any{"id": "claude-opus-5", "max_input_tokens": float64(200000), "max_tokens": float64(8192)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := piMetadata(tt.row, tt.route, piCanonical(stringField(tt.row, "id")))
			if m.API != tt.wantAPI || m.BasePath != tt.wantBase || m.Path != tt.wantPath {
				t.Fatalf("operation = %q %q %q", m.API, m.BasePath, m.Path)
			}
			wantOperations := piOperations(tt.route)
			if !slices.Equal(m.Operations, wantOperations) {
				t.Fatalf("operations = %#v", m.Operations)
			}
			if m.Context == 0 || m.Output == 0 {
				t.Fatalf("missing known model limits: context=%d output=%d", m.Context, m.Output)
			}
			if m.Created == nil && tt.row["created_at"] != nil {
				t.Fatal("provider creation time was discarded")
			}
			if m.Created != nil && *m.Created != tt.row["created_at"] {
				t.Fatalf("created_at = %q", *m.Created)
			}
			if tt.row["created_at"] == nil {
				raw, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				var encoded map[string]any
				if err := json.Unmarshal(raw, &encoded); err != nil {
					t.Fatal(err)
				}
				if value, exists := encoded["created_at"]; !exists || value != nil {
					t.Fatalf("unknown created_at must be null, got %s", raw)
				}
			}
			if m.Family == "" || m.Version == nil {
				t.Fatalf("missing parsed family/version: %#v %#v", m.Family, m.Version)
			}
		})
	}

	qwen := piMetadata(tests[0].row, tests[0].route, "qwen4-max")
	named, err := newV2ModelNames("").assign([]v2ModelNameInput{{publisher: "qwen", wireID: "qwen4.0-max-preview"}})
	if err != nil || named[0].id != qwen.ID || !slices.Contains(named[0].aliases, "qwen4-max-preview") || !slices.Contains(named[0].aliases, "qwen4.0-max-preview") {
		t.Fatalf("Qwen aliases = %#v err=%v", named, err)
	}
	if qwen.Family != "qwen*-max" || !slices.Equal(qwen.Version, []int{4}) {
		t.Fatalf("Qwen family/version = %q %#v", qwen.Family, qwen.Version)
	}
	if qwen.Settings["supportsDeveloperRole"] != false || qwen.Settings["supportsReasoningEffort"] != false || qwen.Settings["thinkingFormat"] != "qwen" {
		t.Fatalf("Qwen compatibility settings = %#v", qwen.Settings)
	}
	codex := piMetadata(tests[1].row, tests[1].route, "gpt-6-test")
	if codex.Context != 128000 {
		t.Fatalf("Codex without a maximum should use the default, got %d", codex.Context)
	}
	body, ok := codex.Settings["body"].(map[string]any)
	if !ok || body["store"] != false {
		t.Fatalf("Codex required body settings = %#v", codex.Settings)
	}
}

func TestV2PiEligibilityUsesProviderAndAccountIdentity(t *testing.T) {
	allowed := piEligibility{selectacct.ScoreKey(accounts.ProviderCodex, "same-id"): {credential: usageStatusCredentialKey(accounts.Account{})}}
	if !allowed.accepts(accounts.Account{ID: "same-id", Provider: accounts.ProviderCodex}) {
		t.Fatal("eligible Codex account was rejected")
	}
	if allowed.accepts(accounts.Account{ID: "same-id", Provider: accounts.ProviderQwenToken}) {
		t.Fatal("same internal ID from another provider inherited eligibility")
	}
	legacy := piEligibility{selectacct.ScoreKey(accounts.ProviderCodex, "legacy"): {credential: usageStatusCredentialKey(accounts.Account{})}}
	if !legacy.accepts(accounts.Account{ID: "legacy", Provider: ""}) {
		t.Fatal("legacy empty-provider accounts should use the Codex routing identity")
	}
}

func TestV2PiCatalogUnknownFactsSerializeAsNull(t *testing.T) {
	m := piMetadata(map[string]any{"id": "model-with-unknown-limits"}, claudeCodeRoute{Name: "custom", API: claudeCodeAPIChat, AccountProvider: accounts.ProviderOpenRouter}, "model-with-unknown-limits")
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var encoded map[string]any
	if err := json.Unmarshal(raw, &encoded); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"context_window", "max_output_tokens", "created_at"} {
		if value, exists := encoded[field]; !exists || value != nil {
			t.Errorf("unknown %s must be null, got %s", field, raw)
		}
	}
	for _, field := range []string{"operations", "thinking_levels", "version", "aliases", "quota"} {
		if value, ok := encoded[field].([]any); !ok || value == nil {
			t.Errorf("%s must be an empty array, got %s", field, raw)
		}
	}
}

func TestV2PiCatalogRefreshesUnknownModelsOncePerWarmInterval(t *testing.T) {
	now := time.Now()
	cache := &piCatalogCache{expires: now.Add(time.Minute), models: []piModel{{ID: "known"}}}
	if !piCacheCanServe(cache, now, "known") {
		t.Fatal("known model should use the warm catalog")
	}
	if piCacheCanServe(cache, now, "new-model") {
		t.Fatal("unknown model should trigger a catalog refresh")
	}
	cache.unknownRefreshAt = now
	if !piCacheCanServe(cache, now.Add(time.Second), "new-model") {
		t.Fatal("repeated unknown model should use the in-flight refresh result")
	}
}

func TestV2PiNextPagePreservesCodexVersion(t *testing.T) {
	got := piNextPage(piCatalogListPath(claudeCodeRoute{Codex: true, AuthMode: accounts.AuthModeOAuth, ListPaths: []string{"/v1/models?client_version=0.162.0"}}), "model/2")
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Query().Get("client_version") != piCodexVersion || parsed.Query().Get("after_id") != "model/2" {
		t.Fatalf("next-page URL = %s", got)
	}
	apiKeyPath := piCatalogListPath(claudeCodeRoute{Codex: true, AuthMode: accounts.AuthModeAPIKey, ListPaths: []string{"/v1/models"}})
	if parsed, err := url.Parse(apiKeyPath); err != nil || parsed.Query().Has("client_version") {
		t.Fatalf("Codex API-key discovery added a client version: %s", apiKeyPath)
	}
}

func TestV2ProviderScopesSeparateFamilyAndFundingBackends(t *testing.T) {
	accountsIn := []accounts.Account{
		{ID: "oauth", Provider: accounts.ProviderQwenOAuth, AuthMode: accounts.AuthModeOAuth},
		{ID: "token", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey},
		{ID: "coding", Provider: accounts.ProviderQwen, AuthMode: accounts.AuthModeAPIKey},
		{ID: "codex", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth},
		{ID: "openai", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey},
	}
	scopes := v2ProviderScopes(accountsIn)
	byID := map[string]v2ProviderScope{}
	for _, scope := range scopes {
		byID[scope.ID] = scope
	}
	if got := len(byID["qwen"].accounts); got != 3 {
		t.Fatalf("Qwen family membership = %d, want all three backends", got)
	}
	if byID["qwen"].Kind != "family" || byID["qwen-token"].Kind != "backend" || byID["qwen-coding"].Kind != "backend" {
		t.Fatalf("Qwen scope kinds: family=%q token=%q coding=%q", byID["qwen"].Kind, byID["qwen-token"].Kind, byID["qwen-coding"].Kind)
	}
	if len(byID["codex"].accounts) != 1 || byID["codex"].accounts[0].AuthMode != accounts.AuthModeOAuth {
		t.Fatalf("Codex OAuth scope leaked another funding mode: %#v", byID["codex"].accounts)
	}
	if len(byID["openai"].accounts) != 1 || byID["openai"].accounts[0].AuthMode != accounts.AuthModeAPIKey {
		t.Fatalf("OpenAI key scope leaked Codex subscriptions: %#v", byID["openai"].accounts)
	}
	if got := byID["qwen-token"].Protocols; !slices.Equal(got, []string{claudeCodeAPIChat, claudeCodeAPIMessages}) {
		t.Fatalf("Token Plan protocols = %#v", got)
	}
}

func TestV2ProviderRoutesEnforceFormatAndNativeWirePaths(t *testing.T) {
	qwenToken := v2ProviderScope{ID: "qwen-token", Kind: "backend", Family: "qwen", Protocols: []string{claudeCodeAPIChat, claudeCodeAPIMessages}}
	qwen := claudeCodeRoute{Name: "qwen-token", API: claudeCodeAPIChat, MessagesPath: "/qwen-token/v1/chat/completions", ListPaths: []string{"/qwen-token/v1/models"}, AccountProvider: accounts.ProviderQwenToken}
	chat, ok := v2ProviderRoute(qwenToken, qwen, claudeCodeAPIChat)
	if !ok || chat.API != claudeCodeAPIChat || chat.MessagesPath != "/qwen-token/v1/chat/completions" {
		t.Fatalf("Chat route = %#v, ok=%v", chat, ok)
	}
	messages, ok := v2ProviderRoute(qwenToken, qwen, claudeCodeAPIMessages)
	if !ok || messages.API != claudeCodeAPIMessages || messages.MessagesPath != "/qwen-anthropic/v1/messages" || messages.ListPaths[0] != "/qwen-anthropic/v1/models" {
		t.Fatalf("Messages route = %#v, ok=%v", messages, ok)
	}
	if _, ok := v2ProviderRoute(qwenToken, qwen, claudeCodeAPIResponses); ok {
		t.Fatal("Token Plan must not advertise Responses without a native adapter")
	}
	if _, ok := v2ProviderRoute(v2ProviderScope{ID: "qwen-coding", Kind: "backend", Family: "qwen", Protocols: []string{claudeCodeAPIChat}}, qwen, claudeCodeAPIChat); ok {
		t.Fatal("Coding Plan backend accepted Token Plan route")
	}
	family := v2ProviderScope{ID: "qwen", Kind: "family", Family: "qwen", Protocols: []string{claudeCodeAPIChat, claudeCodeAPIMessages}}
	if _, ok := v2ProviderRoute(family, claudeCodeRoute{Name: "qwen-oauth", API: claudeCodeAPIChat, AccountProvider: accounts.ProviderQwenOAuth, AuthMode: accounts.AuthModeOAuth}, claudeCodeAPIMessages); ok {
		t.Fatal("Qwen OAuth route inherited Token Plan Messages support")
	}
}

func TestV2ProviderNativePathsComeFromAdapterRegistry(t *testing.T) {
	for _, tc := range []struct {
		provider accounts.Provider
		api      string
		want     string
	}{
		{accounts.ProviderKimi, claudeCodeAPIMessages, "/kimi/v1/messages"},
		{accounts.ProviderQwenToken, claudeCodeAPIMessages, "/qwen-anthropic/v1/messages"},
	} {
		got, ok := v2ProviderNativePath(tc.provider, tc.api)
		if !ok || got != tc.want {
			t.Errorf("native path %s/%s = %q %v", tc.provider, tc.api, got, ok)
		}
	}
}

func TestPiAutomaticQwenRouteUsesUnifiedFamilyAndUnrestrictedFundingMode(t *testing.T) {
	for _, provider := range []accounts.Provider{accounts.ProviderQwenOAuth, accounts.ProviderQwenToken, accounts.ProviderQwen} {
		route := piAutomaticRoute(claudeCodeRoute{Name: string(provider), API: claudeCodeAPIChat, MessagesPath: "/provider/path", AccountProvider: provider, AuthMode: accounts.AuthModeAPIKey})
		if route.Name != "qwen" || route.AccountProvider != accounts.ProviderQwen || route.AuthMode != "" || route.API != claudeCodeAPIChat || route.MessagesPath != "/qwen/v1/chat/completions" {
			t.Errorf("automatic route for %s = %#v", provider, route)
		}
	}
}

func TestV2ProviderScopedCatalogPaths(t *testing.T) {
	for _, tc := range []struct{ provider, api, wantBase, wantPath string }{
		{"qwen-token", claudeCodeAPIChat, "/p/qwen-token", "/p/qwen-token/chat/completions"},
		{"qwen-token", claudeCodeAPIMessages, "/p/qwen-token", "/p/qwen-token/v1/messages"},
		{"codex", claudeCodeAPIResponses, "/p/codex", "/p/codex/responses"},
	} {
		base, path, ok := v2ProviderOperationPaths(tc.provider, tc.api)
		if !ok || base != tc.wantBase || path != tc.wantPath {
			t.Errorf("%s %s => %q %q %v", tc.provider, tc.api, base, path, ok)
		}
	}
}

func TestV2ProviderCatalogAPIRequiresExactProviderOperation(t *testing.T) {
	for _, tc := range []struct {
		path, want string
		ok         bool
	}{
		{"/api/v2/p/qwen-token/chat/completions", claudeCodeAPIChat, true},
		{"/api/v2/p/qwen-token/v1/messages/count_tokens", claudeCodeAPIMessages, true},
		{"/api/v2/p/qwen-token/responses/compact", claudeCodeAPIResponses, true},
		{"/api/v2/p/qwen-token/unknown/responses", "", false},
	} {
		r := httptest.NewRequest(http.MethodPost, tc.path, nil)
		r.SetPathValue("provider", "qwen-token")
		got, ok := v2CatalogAPI(r)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s => %s %v", tc.path, got, ok)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/api/v2/p/qwen-token/models?api=anthropic-messages", nil)
	r.SetPathValue("provider", "qwen-token")
	if got, ok := v2CatalogAPI(r); !ok || got != claudeCodeAPIMessages {
		t.Fatalf("GET alternate API = %s %v", got, ok)
	}
}
