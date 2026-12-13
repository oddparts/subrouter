package proxy

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
	"oddparts.dev/subrouter/session"
)

const (
	v2AcceptanceProxyToken = "fixture-only-proxy-token"
	v2AcceptanceModel      = "k3"
	v2AcceptanceBase       = "/api/v2"
	v2LiveBaseURL          = "https://subrouter.loreland.org/api/v2"
)

type v2AcceptanceCompletion struct {
	Content   string
	Subrouter map[string]json.RawMessage
	Terminal  bool
	Done      bool
}

func v2AcceptanceSession(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal("create acceptance session")
	}
	return "v2-acceptance-" + hex.EncodeToString(b)
}

func v2AcceptanceServer(t *testing.T, upstream *ccFakeUpstream, modelAccounts []accounts.Account) *httptest.Server {
	t.Helper()
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal("create acceptance session store")
	}
	t.Cleanup(claudeCodeBackground.Wait)
	h := Server{
		KimiUpstream:    upstream.url(t, "/kimi"),
		Accounts:        modelAccounts,
		Sessions:        store,
		MaxBodyBytes:    1 << 20,
		LocalProxyToken: v2AcceptanceProxyToken,
	}.Handler()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func v2AcceptanceDo(t *testing.T, client *http.Client, base, method, path, body, sessionID, token string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal("create acceptance request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Subrouter-Session", sessionID)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("acceptance request failed: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func v2ReadCompletion(t *testing.T, resp *http.Response) v2AcceptanceCompletion {
	t.Helper()
	var result v2AcceptanceCompletion
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			result.Done = true
			continue
		}
		var event struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Subrouter map[string]json.RawMessage `json:"subrouter"`
			Error     json.RawMessage            `json:"error"`
		}
		if json.Unmarshal([]byte(data), &event) != nil {
			continue
		}
		for _, choice := range event.Choices {
			result.Content += choice.Delta.Content
		}
		if len(event.Subrouter) != 0 {
			result.Subrouter = event.Subrouter
		}
		if len(event.Error) != 0 && string(event.Error) != "null" {
			result.Terminal = true
		}
		if len(event.Choices) == 0 && len(event.Subrouter) != 0 {
			result.Terminal = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read acceptance stream: %v", err)
	}
	return result
}

func v2EncryptedReasoning(body []byte) string {
	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var event struct {
			Item struct {
				Type             string `json:"type"`
				EncryptedContent string `json:"encrypted_content"`
			} `json:"item"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &event) == nil && event.Item.Type == "reasoning" {
			return event.Item.EncryptedContent
		}
	}
	return ""
}

func v2AssertServingMetadata(t *testing.T, resp *http.Response, result v2AcceptanceCompletion) string {
	t.Helper()
	accountID := resp.Header.Get("X-Subrouter-Account-ID")
	if accountID == "" {
		t.Fatal("serving account header is empty")
	}
	var terminalAccountID string
	if err := json.Unmarshal(result.Subrouter["account_id"], &terminalAccountID); err != nil || terminalAccountID != accountID {
		t.Fatal("terminal event did not name the serving account")
	}
	var cost struct {
		Kind   string            `json:"kind"`
		Debits []json.RawMessage `json:"debits"`
	}
	if err := json.Unmarshal(result.Subrouter["cost"], &cost); err != nil || cost.Kind == "" {
		t.Fatal("terminal event did not include a cost classification")
	}
	return accountID
}

func TestV2AcceptanceCatalogAndPerAccountEligibility(t *testing.T) {
	var served atomic.Value
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/models": func(w http.ResponseWriter, r *http.Request) {
			switch r.Header.Get("Authorization") {
			case "Bearer account-a":
				jsonHandler(`{"data":[{"id":"k3","context_length":262144}]}`)(w, r)
			case "Bearer account-b":
				jsonHandler(`{"data":[{"id":"other-model","context_length":131072}]}`)(w, r)
			default:
				http.Error(w, "fixture request rejected", http.StatusUnauthorized)
			}
		},
		"/kimi/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			served.Store(r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"fixture answer\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		},
	})
	modelAccounts := []accounts.Account{
		{ID: "opaque-account-a", Label: "fixture A", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "account-a"},
		{ID: "opaque-account-b", Label: "fixture B", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "account-b"},
	}
	srv := v2AcceptanceServer(t, up, modelAccounts)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	sessionID := v2AcceptanceSession(t)

	resp := v2AcceptanceDo(t, client, srv.URL, http.MethodGet, v2AcceptanceBase+"/models", "", sessionID, v2AcceptanceProxyToken)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("catalog status = %d, want 200", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal("read catalog")
	}
	var catalog struct {
		Data []struct {
			ID   string `json:"id"`
			Path string `json:"path"`
			API  string `json:"api"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatal("decode catalog")
	}
	count := 0
	for _, model := range catalog.Data {
		if model.ID == v2AcceptanceModel {
			count++
			if model.Path != "/c/openai/chat/completions" || model.API != "openai-completions" {
				t.Fatalf("catalog advertised an unexpected native interface for %q", model.ID)
			}
		}
	}
	if count != 1 {
		t.Fatalf("catalog contains %d rows for %q, want one", count, v2AcceptanceModel)
	}

	resp = v2AcceptanceDo(t, client, srv.URL, http.MethodPost, v2AcceptanceBase+"/c/openai/chat/completions",
		`{"model":"k3","messages":[{"role":"user","content":"Reply with one word."}],"stream":true,"stream_options":{"include_usage":true},"max_tokens":8}`,
		sessionID, v2AcceptanceProxyToken)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat status = %d, want 200", resp.StatusCode)
	}
	completion := v2ReadCompletion(t, resp)
	if !strings.Contains(completion.Content, "fixture answer") || !completion.Done {
		t.Fatal("chat stream did not contain a completed answer")
	}
	if got, _ := served.Load().(string); got != "Bearer account-a" {
		t.Fatal("model was sent to an account that did not advertise it")
	}
	v2AssertServingMetadata(t, resp, completion)
}

func TestV2AcceptanceCodexAccountSwitchReplaysHistory(t *testing.T) {
	const sessionID = "v2-switch-fixture-session"
	var upstreamAccounts []string
	var upstreamAccountsMu sync.Mutex
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/codex/models": jsonHandler(`{"models":[{"slug":"gpt-switch-fixture","context_window":128000,"max_output_tokens":4096}]}`),
		"/codex/responses": func(w http.ResponseWriter, r *http.Request) {
			upstreamAccountsMu.Lock()
			upstreamAccounts = append(upstreamAccounts, r.Header.Get("Authorization"))
			upstreamAccountsMu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(r.Header.Get("Authorization"), "account-a") {
				_, _ = fmt.Fprintf(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"reasoning\",\"id\":\"rs_fixture\",\"encrypted_content\":%q}}\n\n", "fixture-encrypted-reasoning-opaque")
				_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"I will use the visible fact.\"}\n\n")
				_, _ = io.WriteString(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"call_fixture\",\"name\":\"lookup\",\"arguments\":\"{\\\"key\\\":\\\"visible fact\\\"}\"}}\n\n")
			} else {
				raw, _ := io.ReadAll(r.Body)
				for _, expected := range []string{"fixture-encrypted-reasoning-opaque", "visible fact", "call_fixture", "tool result from prior turn"} {
					if !strings.Contains(string(raw), expected) {
						t.Errorf("moved turn omitted prior history component %q", expected)
					}
				}
				_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"remembered visible fact\"}\n\n")
			}
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
		},
	})
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal("create account-switch session store")
	}
	if _, err := store.Put("codex", sessionID, "account-a", ""); err != nil {
		t.Fatal("seed account-switch assignment")
	}
	modelAccounts := []accounts.Account{
		{ID: "account-a", Label: "fixture Codex A", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "account-a"},
		{ID: "account-b", Label: "fixture Codex B", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "account-b"},
	}
	scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
		{AccountID: "account-a", Provider: accounts.ProviderCodex, Headroom: 1, ShortHeadroom: 1},
		{AccountID: "account-b", Provider: accounts.ProviderCodex, Headroom: 1, ShortHeadroom: 1},
	}))
	server := Server{
		CodexUpstream:   up.url(t, "/codex"),
		Accounts:        modelAccounts,
		Sessions:        store,
		LocalProxyToken: v2AcceptanceProxyToken,
		SchedulerRef:    scheduler,
	}.Handler()
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	t.Cleanup(claudeCodeBackground.Wait)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	first := v2AcceptanceDo(t, client, srv.URL, http.MethodPost, v2AcceptanceBase+"/c/openai/responses",
		`{"model":"gpt-switch-fixture","input":[{"role":"user","content":"Remember the visible fact and call lookup for it."}],"stream":true,"max_output_tokens":32}`,
		sessionID, v2AcceptanceProxyToken)
	firstBody, err := io.ReadAll(first.Body)
	if err != nil || first.StatusCode != http.StatusOK || !strings.Contains(string(firstBody), "response.completed") || !strings.Contains(string(firstBody), "I will use the visible fact.") {
		t.Fatal("first Codex turn did not complete with encrypted reasoning")
	}
	encryptedReasoning := v2EncryptedReasoning(firstBody)
	if encryptedReasoning == "" {
		t.Fatal("first Codex turn did not return encrypted reasoning")
	}
	firstID := first.Header.Get("X-Subrouter-Account-ID")
	if firstID == "" {
		t.Fatal("first Codex turn did not identify its serving account")
	}
	_ = first.Body.Close()
	// Exhaust the sticky account after turn A so turn B must move within the
	// same eligible Codex pool.
	scheduler.MarkExhausted(accounts.ProviderCodex, "account-a", "")
	second := v2AcceptanceDo(t, client, srv.URL, http.MethodPost, v2AcceptanceBase+"/c/openai/responses",
		fmt.Sprintf(`{"model":"gpt-switch-fixture","input":[{"role":"user","content":"Remember the visible fact and call lookup for it."},{"type":"reasoning","id":"rs_fixture","encrypted_content":%q},{"type":"function_call","call_id":"call_fixture","name":"lookup","arguments":"{\"key\":\"visible fact\"}"},{"type":"function_call_output","call_id":"call_fixture","output":"tool result from prior turn"},{"role":"user","content":"Now use the visible fact."}],"stream":true,"max_output_tokens":32}`, encryptedReasoning),
		sessionID, v2AcceptanceProxyToken)
	defer second.Body.Close()
	secondBody, err := io.ReadAll(second.Body)
	if err != nil || second.StatusCode != http.StatusOK || !strings.Contains(string(secondBody), "response.completed") || !strings.Contains(string(secondBody), "remembered visible fact") {
		t.Fatal("moved Codex turn did not complete using prior visible context")
	}
	if second.Header.Get("X-Subrouter-Account-ID") == "" || second.Header.Get("X-Subrouter-Account-ID") == firstID {
		t.Fatal("Codex session did not move to a different opaque account ID")
	}
	upstreamAccountsMu.Lock()
	defer upstreamAccountsMu.Unlock()
	if len(upstreamAccounts) != 2 || upstreamAccounts[0] != "Bearer account-a" || upstreamAccounts[1] != "Bearer account-b" {
		t.Fatal("Codex conversation did not use exactly the expected two eligible accounts")
	}
}

func TestV2AcceptanceInterruptedStreamDoesNotRetry(t *testing.T) {
	var sends atomic.Int32
	var attempted atomic.Value
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/models": jsonHandler(`{"data":[{"id":"k3"}]}`),
		"/kimi/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			sends.Add(1)
			attempted.Store(r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial output\"}}]}\n\n")
			w.(http.Flusher).Flush()
		},
	})
	modelAccounts := []accounts.Account{
		{ID: "opaque-account-a", Label: "fixture A", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "account-a"},
		{ID: "opaque-account-b", Label: "fixture B", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "account-b"},
	}
	srv := v2AcceptanceServer(t, up, modelAccounts)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp := v2AcceptanceDo(t, client, srv.URL, http.MethodPost, v2AcceptanceBase+"/c/openai/chat/completions",
		`{"model":"k3","messages":[{"role":"user","content":"Reply with one word."}],"stream":true,"stream_options":{"include_usage":true},"max_tokens":8}`,
		v2AcceptanceSession(t), v2AcceptanceProxyToken)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat status = %d, want streamed 200", resp.StatusCode)
	}
	completion := v2ReadCompletion(t, resp)
	if !strings.Contains(completion.Content, "partial output") || !completion.Terminal || completion.Done {
		t.Fatal("interrupted stream must expose a client error after the visible delta and omit success")
	}
	if sends.Load() != 1 {
		t.Fatalf("upstream attempts = %d, want exactly one after stream output", sends.Load())
	}
	account, _ := attempted.Load().(string)
	if account != "Bearer account-a" && account != "Bearer account-b" {
		t.Fatal("stream attempt did not use one of the eligible accounts")
	}
}

func TestV2AcceptanceLiveLoreland(t *testing.T) {
	if os.Getenv("SUBROUTER_V2_LIVE_ACCEPTANCE") != "1" {
		t.Skip("set SUBROUTER_V2_LIVE_ACCEPTANCE=1 to run the public acceptance checks")
	}
	token := os.Getenv("SUBROUTER_TOKEN")
	if token == "" {
		t.Fatal("SUBROUTER_TOKEN is required when live acceptance is explicitly enabled")
	}
	client := &http.Client{
		Timeout: 45 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are disabled for the fixed live acceptance destination")
		},
	}
	sessionID := v2AcceptanceSession(t)
	resp, err := v2AcceptanceLiveRequest(t, client, http.MethodGet, "/models", "", sessionID, token)
	if err != nil {
		t.Fatal("public catalog request failed")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("public catalog returned HTTP %d", resp.StatusCode)
	}
	var catalog struct {
		Data []struct {
			ID   string `json:"id"`
			Path string `json:"path"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&catalog); err != nil {
		resp.Body.Close()
		t.Fatal("public catalog response was invalid")
	}
	resp.Body.Close()
	astraCount := 0
	available := map[string]bool{}
	for _, model := range catalog.Data {
		if model.ID == "gpt-6.3-astra" {
			astraCount++
		}
		if model.Path == "/c/openai/chat/completions" {
			available[model.ID] = true
		}
	}
	if astraCount != 1 {
		t.Fatalf("public catalog contains %d rows for gpt-6.3-astra, want one", astraCount)
	}
	usageResp, err := v2AcceptanceLiveRequest(t, client, http.MethodGet, "/usage", "", v2AcceptanceSession(t), token)
	if err != nil {
		t.Fatal("public usage request failed")
	}
	if usageResp.StatusCode != http.StatusOK {
		usageResp.Body.Close()
		t.Fatalf("public usage returned HTTP %d", usageResp.StatusCode)
	}
	var usage struct {
		Accounts []struct {
			ID      string            `json:"id"`
			State   string            `json:"state"`
			Models  []string          `json:"models"`
			Windows []json.RawMessage `json:"windows"`
		} `json:"accounts"`
	}
	if err := json.NewDecoder(usageResp.Body).Decode(&usage); err != nil {
		usageResp.Body.Close()
		t.Fatal("public usage response was invalid")
	}
	usageResp.Body.Close()
	eligible := map[string]map[string]bool{}
	validStates := map[string]bool{"serving": true, "disabled_by_user": true, "disabled_by_provider": true, "login_required": true}
	seenAccounts := map[string]bool{}
	hasWindows := false
	for _, account := range usage.Accounts {
		if account.ID == "" || seenAccounts[account.ID] || !validStates[account.State] {
			t.Fatal("public usage has a missing/duplicate opaque account ID or invalid state")
		}
		seenAccounts[account.ID] = true
		if len(account.Windows) > 0 {
			hasWindows = true
		}
		eligible[account.ID] = map[string]bool{}
		for _, model := range account.Models {
			eligible[account.ID][model] = true
		}
	}
	if len(usage.Accounts) == 0 || !hasWindows {
		t.Fatal("public usage omitted accounts or all usage windows")
	}
	for _, model := range []string{"qwen4-max", "k3"} {
		if !available[model] {
			t.Fatalf("public catalog does not advertise required model %q on the native chat path", model)
		}
		t.Run(model, func(t *testing.T) {
			liveV2Chat(t, client, v2AcceptanceSession(t), token, model, eligible)
		})
	}
}

func liveV2Chat(t *testing.T, client *http.Client, sessionID, token, model string, eligible map[string]map[string]bool) {
	t.Helper()
	resp, err := v2AcceptanceLiveRequest(t, client, http.MethodPost, "/c/openai/chat/completions",
		fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"Reply only: ok"}],"stream":true,"stream_options":{"include_usage":true},"max_tokens":128}`, model), sessionID, token)
	if err != nil {
		t.Fatal("public chat request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("public chat returned HTTP %d", resp.StatusCode)
	}
	completion := v2ReadCompletion(t, resp)
	if strings.TrimSpace(completion.Content) == "" || !completion.Done {
		t.Fatal("public chat did not produce a completed response")
	}
	var accountID string
	if json.Unmarshal(completion.Subrouter["account_id"], &accountID) != nil || accountID == "" {
		t.Fatal("public terminal event did not identify the serving account")
	}
	if resp.Header.Get("X-Subrouter-Account-ID") != accountID || !eligible[accountID][model] {
		t.Fatal("public response identity does not match an account advertising the requested model")
	}
	var cost map[string]json.RawMessage
	if json.Unmarshal(completion.Subrouter["cost"], &cost) != nil || len(cost) == 0 {
		t.Fatal("public terminal event did not include cost metadata")
	}
}

func v2AcceptanceLiveRequest(t *testing.T, client *http.Client, method, path, body, sessionID, token string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, v2LiveBaseURL+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Subrouter-Session", sessionID)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return client.Do(req)
}
