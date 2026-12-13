package proxy

import (
	"encoding/json"
	"net/url"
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
			if len(m.Operations) != 1 || m.Operations[0] != "generate" {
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

	qwen := piMetadata(tests[0].row, tests[0].route, "qwen4-max-preview")
	if len(qwen.Aliases) != 1 || qwen.Aliases[0] != "qwen4.0-max-preview" {
		t.Fatalf("Qwen aliases = %#v", qwen.Aliases)
	}
	if qwen.Settings["supportsDeveloperRole"] != false || qwen.Settings["supportsReasoningEffort"] != false || qwen.Settings["thinkingFormat"] != "qwen" {
		t.Fatalf("Qwen compatibility settings = %#v", qwen.Settings)
	}
	codex := piMetadata(tests[1].row, tests[1].route, "gpt-6-test")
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
