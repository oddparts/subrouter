package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/session"
)

func metadataInputs(t *testing.T) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, name := range []string{"anthropic", "openai", "openai-codex"} {
		b, err := os.ReadFile(filepath.Join("testdata/model-metadata", name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		out["/"+name+".json"] = b
	}
	return out
}

func TestModelMetadataRefresh(t *testing.T) {
	response := metadataInputs(t)["/anthropic.json"]
	mode := "initial"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/anthropic.json" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected source request")
		}
		if mode != "initial" && r.Header.Get("If-None-Match") != `"fixture"` {
			t.Error("missing conditional request")
		}
		w.Header().Set("ETag", `"fixture"`)
		switch mode {
		case "not modified":
			w.WriteHeader(304)
		case "malformed":
			_, _ = w.Write([]byte(`{"id":"different"}`))
		case "withdrawn":
			_, _ = w.Write([]byte(`{"id":"anthropic","models":{}}`))
		default:
			_, _ = w.Write(response)
		}
	}))
	defer server.Close()
	m := NewModelMetadata()
	m.base = server.URL + "/"
	m.observe(metadataRoute{profile: "anthropic"})
	now := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)
	m.refresh(t.Context(), now)
	const id = "claude-haiku-5-5"
	if got := m.snapshot(now)["anthropic"].models[id].verifiedAt; got != "2026-12-20" {
		t.Fatalf("verified_at = %q", got)
	}
	mode = "not modified"
	now = now.Add(24 * time.Hour)
	m.refresh(t.Context(), now)
	if got := m.snapshot(now)["anthropic"]; !got.checked.Equal(now) || got.models[id].verifiedAt != "2026-12-20" {
		t.Fatal("304 replaced claim or failed to renew freshness")
	}
	mode = "malformed"
	m.refresh(t.Context(), now.Add(6*time.Hour))
	if m.snapshot(now.Add(47 * time.Hour))["anthropic"].models[id].ID != id {
		t.Fatal("malformed response dropped a valid claim")
	}
	if _, ok := m.snapshot(now.Add(48 * time.Hour))["anthropic"]; ok {
		t.Fatal("stale shard still published")
	}
	mode = "withdrawn"
	m.refresh(t.Context(), now.Add(49*time.Hour))
	if got := m.snapshot(now.Add(49 * time.Hour))["anthropic"]; got.models == nil || len(got.models) != 0 {
		t.Fatal("withdrawn claims still published")
	}
}

func TestPiMetadataReferenceRequiresExactRelease(t *testing.T) {
	const release = "2026-07-16"
	route := piMetadataRoute(accounts.ProviderKimi, accounts.AuthModeOAuth)
	shards := map[string]metadataShard{
		route.profile: {models: map[string]feedModel{
			"k3": {ID: "k3", CanonicalID: "moonshotai/kimi-k3", Released: release},
		}},
		route.tariff: {models: map[string]feedModel{
			"kimi-k3": {ID: "kimi-k3", CanonicalID: "moonshotai/kimi-k3", Released: release},
		}},
	}
	if got := piReferenceModel(shards, route, "k3"); got.ID != "kimi-k3" {
		t.Fatalf("canonical release did not match: %q", got.ID)
	}
	if got := piReferenceModel(shards, route, "k3-preview"); got.ID != "" {
		t.Fatalf("unbound preview inherited reference price: %q", got.ID)
	}
	row := shards[route.tariff].models["kimi-k3"]
	row.Released = "2026-12-20"
	shards[route.tariff].models[row.ID] = row
	if got := piReferenceModel(shards, route, "k3"); got.ID != "" {
		t.Fatalf("different release inherited reference price: %q", got.ID)
	}
}

func TestPiModelMetadataKeepsNativeDisplayName(t *testing.T) {
	const id = "claude-haiku-5-5"
	route := claudeCodeRoute{AccountProvider: accounts.ProviderClaude, API: claudeCodeAPIMessages}
	model := piMetadata(nil, route, id)
	model.merge(piMetadata(map[string]any{"display_name": "Native Haiku name"}, route, id))
	model.allowed["claude"] = piBinding{provider: accounts.ProviderClaude, model: id}
	models := parseModelFeed("anthropic", metadataInputs(t)["/anthropic.json"])
	model.applyPublishedMetadata(map[string]metadataShard{"anthropic": {models: models}})
	if model.ID != id || model.Name != "Native Haiku name" || model.Profile == nil {
		t.Fatalf("native name lost: id=%q name=%q profile=%v", model.ID, model.Name, model.Profile)
	}
}

func TestPiModelMetadataFillsMissingContextWindow(t *testing.T) {
	feed := []byte(`{"id":"alibaba-token-plan","models":{"qwen4-max":{"id":"qwen4-max","name":"Qwen4 Max","description":"Flagship Qwen model","limit":{"context":1000000,"output":262144}}}}`)
	models := parseModelFeed("alibaba-token-plan", feed)
	if models == nil || models["qwen4-max"].Limit.Context != 1000000 || models["qwen4-max"].Limit.Output != 262144 {
		t.Fatalf("limit not parsed: %#v", models)
	}
	route := piMetadataRoute(accounts.ProviderQwenToken, accounts.AuthModeAPIKey)
	shards := map[string]metadataShard{route.profile: {models: models}}

	// Token Plan's /models omits context_window; the sourced profile fills it.
	missing := piMetadata(map[string]any{"id": "qwen4-max"}, claudeCodeRoute{AccountProvider: accounts.ProviderQwen, API: claudeCodeAPIChat}, "qwen4-max")
	missing.allowed["qw1"] = piBinding{provider: accounts.ProviderQwenToken, auth: accounts.AuthModeAPIKey, model: "qwen4-max"}
	missing.applyPublishedMetadata(shards)
	if missing.Context != 1000000 {
		t.Fatalf("missing context_window not filled from profile: %d", missing.Context)
	}

	// A window the provider itself reported wins over the public profile.
	reported := piMetadata(map[string]any{"id": "qwen4-max", "context_window": float64(262144)}, claudeCodeRoute{AccountProvider: accounts.ProviderQwen, API: claudeCodeAPIChat}, "qwen4-max")
	reported.allowed["qw1"] = piBinding{provider: accounts.ProviderQwenToken, auth: accounts.AuthModeAPIKey, model: "qwen4-max"}
	reported.applyPublishedMetadata(shards)
	if reported.Context != 262144 {
		t.Fatalf("provider-reported context_window overwritten: %d", reported.Context)
	}
}

func TestPiModelMetadataFixture(t *testing.T) {
	inputs := metadataInputs(t)
	feeds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if raw := inputs[r.URL.Path]; raw != nil {
			_, _ = w.Write(raw)
			return
		}
		http.NotFound(w, r)
	}))
	defer feeds.Close()
	metadata := NewModelMetadata()
	metadata.base = feeds.URL + "/"
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/claude/v1/models": jsonHandler(`{"data":[{"id":"claude-haiku-5-5"}]}`),
		"/codex/models":     jsonHandler(`{"models":[{"slug":"gpt-6.2-sol","context_window":272000,"supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"},{"effort":"ultra"}]},{"slug":"gpt-6.2-sol-next"}]}`),
	})
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := Server{
		ClaudeUpstream: up.url(t, "/claude"), CodexUpstream: up.url(t, "/codex"), ModelMetadata: metadata,
		Sessions: store, MaxBodyBytes: 1 << 20,
		Accounts: []accounts.Account{
			{ID: "claude", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fake-claude"},
			{ID: "codex", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fake-codex"},
		},
	}.Handler()
	initial := piRequest(h, "models", "")
	if initial.Code != 200 || bytes.Contains(initial.Body.Bytes(), []byte(`"profile"`)) {
		t.Fatalf("initial catalog %d %s", initial.Code, initial.Body)
	}
	metadata.refresh(context.Background(), time.Now())
	for name, shard := range metadata.shards {
		for id, row := range shard.models {
			row.verifiedAt = "2026-12-20"
			shard.models[id] = row
		}
		metadata.shards[name] = shard
	}
	conditional := func(tag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/v2/models", nil)
		r.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := conditional(initial.Header().Get("ETag"))
	if w.Code != 200 || w.Header().Get("ETag") == initial.Header().Get("ETag") {
		t.Fatalf("metadata-only change did not invalidate ETag: %d; initial catalog: %s", w.Code, initial.Body)
	}
	if again := conditional(w.Header().Get("ETag")); again.Code != 304 {
		t.Fatalf("unchanged catalog returned %d", again.Code)
	}
	var result struct {
		Data    []piModel
		Partial bool
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.Data) != 3 || result.Partial {
		t.Fatalf("catalog %v: %s", err, w.Body)
	}
	haiku, sol, successor := result.Data[0], result.Data[1], result.Data[2]
	if haiku.ID != "claude-haiku-5-5" || haiku.Name != "Claude Haiku 5.5" || haiku.Profile == nil || len(haiku.Pricing) != 2 || haiku.Pricing[0].InputTokens == nil || *haiku.Pricing[0].InputTokens.Max != 100000 || haiku.Pricing[1].InputTokens == nil || *haiku.Pricing[1].InputTokens.Min != 100001 {
		t.Fatalf("Haiku prices: %#v", haiku.Pricing)
	}
	if sol.ID != "gpt-6.2-sol" || sol.Name != "GPT-6.2-Sol" || sol.Effort == nil || sol.Effort.DefaultLevel != "low" || len(sol.Effort.Levels) != 2 || sol.Effort.Levels[0].Description != "Fast responses with lighter reasoning" || len(sol.Pricing) != 2 || !slices.Contains(sol.Thinking, "low") || sol.Pricing[0].Kind != "api_reference" || sol.Pricing[0].InputPerMillion != 2 {
		t.Fatalf("Sol metadata missing: %s", w.Body)
	}
	if successor.ID != "gpt-6.2-sol-next" || successor.Profile != nil || successor.Effort != nil || len(successor.Pricing) != 0 {
		t.Fatal("new release inherited metadata")
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	wire["as_of"] = json.RawMessage(`"2026-12-20T00:00:00Z"`)
	got, err := json.MarshalIndent(wire, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata/model-metadata", "catalog.json")
	if os.Getenv("UPDATE_MODEL_METADATA_FIXTURE") == "1" {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("fixture mismatch (%v); regenerate with UPDATE_MODEL_METADATA_FIXTURE=1", err)
	}
}
