package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestV2AzureScopedResponses(t *testing.T) {
	parse := func(raw string) *url.URL {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	azureCalls, otherCalls := 0, 0
	const publicModel = "gpt-5.3-codex"
	const deployment = "gpt-5.3-deployment"
	const actualModel = "gpt-5.3-mini"
	logPath := filepath.Join(t.TempDir(), "cost.jsonl")
	s := Server{
		LocalProxyToken: "synthetic-proxy-key",
		AzureCodex: &AzureCodexConfig{
			Models: []string{"gpt-5.3*"}, CostLogPath: logPath,
			Endpoints: []AzureCodexEndpoint{
				{BaseURL: parse("https://other.invalid/v1"), APIKey: "synthetic-key", Deployments: map[string]string{publicModel: "other"}},
				{BaseURL: parse("https://private-azure.invalid/openai/v1"), APIKey: "synthetic-key", Deployments: map[string]string{publicModel: deployment, "*": "gpt-5.3-default"}},
			},
			Transport: proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "private-azure.invalid" {
					otherCalls++
				} else {
					azureCalls++
				}
				var req struct {
					Model  string `json:"model"`
					Stream bool   `json:"stream"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != deployment || r.URL.Path != "/openai/v1/responses" {
					t.Error("request missed the configured Azure deployment")
				}
				contentType := "application/json"
				body := `{"model":"` + actualModel + `","usage":{"input_tokens":100,"output_tokens":20}}`
				if req.Stream {
					contentType = "text/event-stream"
					body = "event: response.created\ndata: " + `{"type":"response.created","response":{"model":"` + deployment + `"}}` + "\n\n" +
						"event: response.completed\ndata: " + `{"type":"response.completed","response":{"model":"unpriced","usage":{"input_tokens":100,"output_tokens":20}}}` + "\n\n"
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}},
					Body: io.NopCloser(strings.NewReader(body))}, nil
			}),
		},
	}
	h := s.Handler()
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, v2Base+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+s.LocalProxyToken)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if !s.v2AzureConfigured() {
		t.Fatal("Azure scope with a configured model is missing")
	}
	w := request(http.MethodGet, "/p/azure/models", "")
	var catalog struct {
		Data []piModel `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &catalog); err != nil || w.Code != http.StatusOK ||
		len(catalog.Data) != 1 || catalog.Data[0].ID != publicModel || catalog.Data[0].Path != "/p/azure/responses" {
		t.Fatalf("Azure catalog status = %d, body = %s", w.Code, w.Body.String())
	}
	w = request(http.MethodGet, "/p/azure/models/"+publicModel, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), publicModel) {
		t.Fatalf("Azure model status = %d, body = %s", w.Code, w.Body.String())
	}
	w = request(http.MethodPost, "/p/azure/responses", `{"model":"gpt-5.3-default"}`)
	if w.Code != http.StatusNotFound || azureCalls != 0 || otherCalls != 0 {
		t.Fatalf("unlisted model status = %d, Azure calls = %d, other calls = %d", w.Code, azureCalls, otherCalls)
	}
	w = request(http.MethodPost, "/c/openai/responses", `{"model":"gpt-5.3-codex"}`)
	if w.Code < 400 || azureCalls != 0 || otherCalls != 0 {
		t.Fatalf("automatic scope status = %d, Azure calls = %d, other calls = %d", w.Code, azureCalls, otherCalls)
	}
	w = request(http.MethodPost, "/p/azure/responses", `{"model":"gpt-5.3-codex"}`)
	var response struct {
		Accounting piAccounting `json:"subrouter"`
	}
	wantCost := (azureCodexUsage{InputTokens: 100, OutputTokens: 20}).costUSD(actualModel)
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK ||
		azureCalls != 1 || otherCalls != 0 || response.Accounting.AccountID == nil ||
		!v2IdentityIDValid(*response.Accounting.AccountID) || response.Accounting.Cost.Kind != "estimated" ||
		len(response.Accounting.Cost.Debits) != 1 || response.Accounting.Cost.Debits[0].Amount != wantCost ||
		w.Header().Get(v2ReceiptProofHeader) == "" || strings.Contains(w.Body.String(), "private-azure") {
		t.Fatalf("Azure response status = %d, body = %s", w.Code, w.Body.String())
	}
	raw, err := os.ReadFile(logPath)
	var cost azureCodexCostRecord
	if err != nil || json.Unmarshal(raw, &cost) != nil || cost.Usage.InputTokens != 100 || cost.CostUSD != wantCost {
		t.Fatalf("Azure cost record missing or invalid: %v", err)
	}
	w = request(http.MethodPost, "/p/azure/responses", `{"model":"gpt-5.3-codex","stream":true}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"kind":"unknown"`) ||
		azureCalls != 2 || otherCalls != 0 {
		t.Fatalf("unpriced terminal model status = %d, body = %s", w.Code, w.Body.String())
	}
	w = request(http.MethodGet, "/usage", "")
	var usage struct {
		Accounts []piAccount `json:"accounts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &usage); err != nil || w.Code != http.StatusOK || len(usage.Accounts) != 1 {
		t.Fatalf("Azure usage status = %d, body = %s", w.Code, w.Body.String())
	}
	account := usage.Accounts[0]
	if account.ID != *response.Accounting.AccountID || account.Pool != "azure" || account.AuthMode != accounts.AuthModeAPIKey ||
		len(account.Models) != 1 || account.Models[0] != publicModel || len(account.Windows) != 0 {
		t.Fatalf("Azure usage did not match the responding account: %s", w.Body.String())
	}
}
