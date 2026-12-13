package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestParseGoogleCatalogPageFiltersAndNormalizes(t *testing.T) {
	data := []byte(`{"models":[
		{"name":"models/gemini-4-hydrogen","displayName":"Hydrogen","inputTokenLimit":262144,"outputTokenLimit":32768,"supportedGenerationMethods":["generateContent"],"inputModalities":["TEXT","IMAGE"]},
		{"name":"models/text-embedding-004","supportedGenerationMethods":["embedContent"]},
		{"name":"models/gemini-bad/id","supportedGenerationMethods":["generateContent"]},
		{"name":"models/gemini-unsupported","supportedGenerationMethods":["countTokens"]}
	],"nextPageToken":"next"}`)
	rows, next, ok := parseGoogleCatalogPage(data, accounts.ProviderGemini)
	if !ok || next != "next" || len(rows) != 1 {
		t.Fatalf("unexpected parse result: ok=%v next=%q rows=%d", ok, next, len(rows))
	}
	row := rows[0]
	if row["id"] != "gemini-4-hydrogen" || row["display_name"] != "Hydrogen" || row["context_window"] != float64(262144) || row["max_output_tokens"] != float64(32768) || row["supports_image_in"] != true {
		t.Fatalf("unexpected model metadata: %#v", row)
	}
}

func TestParseAntigravityCatalogPageUsesWireIDsAndCapabilities(t *testing.T) {
	data := []byte(`{"models":{
		"gemini-4-hydrogen-low":{"model":"wrong-alias","displayName":"Hydrogen Low","supportsImages":true,"supportsThinking":true,"maxTokens":262144,"maxOutputTokens":32768,"thinkingLevel":"HIGH"},
		"gemini-4-hydrogen-tiered":{"displayName":"Tiered"},
		"gemini-4-hydrogen-sonar":{"displayName":"Sonar"},
		"gemini-4-hydrogen-worker-fast":{"displayName":"Worker"},
		"gemini-4-partner-preview":{"displayName":"Partner"},
		"gemini-4-internal-preview":{"displayName":"Internal"},
		"claude-sonnet-4":{"displayName":"Claude"}
	},"commandModelIds":["not-a-model"]}`)
	rows, next, ok := parseGoogleCatalogPage(data, accounts.ProviderAntigravity)
	if !ok || next != "" || len(rows) != 1 {
		t.Fatalf("unexpected parse result: ok=%v next=%q rows=%d", ok, next, len(rows))
	}
	row := rows[0]
	if row["id"] != "gemini-4-hydrogen-low" || row["display_name"] != "Hydrogen Low" || row["context_window"] != float64(262144) || row["max_output_tokens"] != float64(32768) || row["supports_image_in"] != true || row["supported_reasoning_levels"] == nil {
		t.Fatalf("unexpected model metadata: %#v", row)
	}
}

func TestGoogleAccountCatalogPaginatesGeminiAPI(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != http.MethodGet || r.URL.Path != "/v1beta/models" || r.Header.Get("X-Goog-Api-Key") != "test-api-key" {
			t.Errorf("unexpected request shape: method=%s path=%s", r.Method, r.URL.Path)
		}
		if requests == 1 {
			_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-4-a","supportedGenerationMethods":["generateContent"]}],"nextPageToken":"page-2"}`))
			return
		}
		if r.URL.Query().Get("pageToken") != "page-2" {
			t.Errorf("second page token missing")
		}
		_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-4-b","supportedGenerationMethods":["generateContent"]}]}`))
	}))
	defer server.Close()
	upstream, _ := url.Parse(server.URL)
	catalog, ok := (Server{GeminiUpstream: upstream}).googleAccountCatalog(context.Background(), accounts.Account{
		Provider: accounts.ProviderGemini, AuthMode: accounts.AuthModeAPIKey, Token: "test-api-key",
	})
	if !ok || requests != 2 || len(catalog) != 2 || catalog[0]["id"] != "gemini-4-a" || catalog[1]["id"] != "gemini-4-b" {
		t.Fatalf("unexpected catalog result: ok=%v requests=%d rows=%#v", ok, requests, catalog)
	}
}

func TestGoogleAccountCatalogAntigravityRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1internal:fetchAvailableModels" || r.Header.Get("Authorization") != "Bearer test-oauth" {
			t.Errorf("unexpected Antigravity request shape: method=%s path=%s", r.Method, r.URL.Path)
		}
		if r.ContentLength != 2 {
			t.Errorf("expected empty JSON request")
		}
		_, _ = w.Write([]byte(`{"models":{"gemini-4-hydrogen":{"model":"wrong-alias","displayName":"Hydrogen","supportsThinking":true,"maxTokens":262144,"maxOutputTokens":32768}}}`))
	}))
	defer server.Close()
	upstream, _ := url.Parse(server.URL)
	catalog, ok := (Server{AntigravityUpstream: upstream}).googleAccountCatalog(context.Background(), accounts.Account{
		Provider: accounts.ProviderAntigravity, AuthMode: accounts.AuthModeOAuth, Token: "test-oauth",
	})
	if !ok || len(catalog) != 1 || catalog[0]["id"] != "gemini-4-hydrogen" {
		t.Fatalf("unexpected catalog result: ok=%v rows=%#v", ok, catalog)
	}
}

func TestGoogleAccountCatalogRejectsRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect target must not be followed")
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirect.Close()
	upstream, _ := url.Parse(redirect.URL)
	_, ok := (Server{GeminiUpstream: upstream}).googleAccountCatalog(context.Background(), accounts.Account{
		Provider: accounts.ProviderGemini, AuthMode: accounts.AuthModeAPIKey, Token: "test-api-key",
	})
	if ok {
		t.Fatal("redirect response must not qualify a catalog")
	}
}
