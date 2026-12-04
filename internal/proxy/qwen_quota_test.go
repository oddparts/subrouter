package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
	"oddparts.dev/subrouter/internal/agents/qwensubscription"
	"oddparts.dev/subrouter/selectacct"
)

func TestQwenQuotaProtectedEnrollmentPublishesWeeklyUsage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	store := qwensubscription.Store{Dir: t.TempDir()}
	acct, err := store.SaveManagedCredential("work", qwensubscription.CredentialInfo{AccessToken: "inference-access", RefreshToken: "inference-refresh", Subject: "owner", Email: "owner@example.test", MemberType: "plus", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	var expired atomic.Bool
	var refreshes atomic.Int32
	var requests atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		var body string
		headers := make(http.Header)
		switch r.URL.String() {
		case "https://auth.qwen.ai/api/v2/auths/refresh":
			refreshes.Add(1)
			if r.Header.Get("Authorization") != "" {
				t.Error("web session refresh received a bearer")
			}
			if _, err := r.Cookie("refresh_token"); err != nil {
				t.Error("session refresh omitted owned cookies")
			}
			if expired.Load() {
				body = `{"success":false,"httpCode":401,"errorCode":"NOT_LOGIN"}`
			} else {
				headers.Add("Set-Cookie", "refresh_token=rotated-cookie; Path=/; Secure; HttpOnly")
				body = `{"success":true,"data":{"access_token":"quota-secret","expires_in":900}}`
			}
		case "https://auth.qwen.ai/api/oauth/userinfo":
			if r.Header.Get("Authorization") != "Bearer inference-access" {
				t.Error("quota key reached inference userinfo")
			}
			body = `{"sub":"owner","email":"owner@example.test","member_type":"plus"}`
		default:
			if r.Header.Get("Authorization") != "Bearer quota-secret" {
				t.Error("inference grant reached web quota API")
			}
			if expired.Load() {
				body = `{"success":false,"httpCode":401,"errorCode":"NOT_LOGIN"}`
				break
			}
			if r.URL.Host == "auth.qwen.ai" && r.URL.Path == "/api/v2/auths/" {
				body = `{"success":true,"data":{"id":"web-owner","email":"owner@example.test"}}`
			} else if r.URL.Host == "sg-entitlement.qwen.com" && r.URL.Path == "/api/entitlement/agent/usage" {
				data, _ := json.Marshal(map[string]any{"success": true, "data": map[string]any{"remainingPercent": 62.5, "resetAt": time.Now().Add(3 * 24 * time.Hour).UnixMilli()}})
				body = string(data)
			} else {
				t.Errorf("unexpected quota endpoint %s", r.URL.String())
				body = `{}`
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Header: headers, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	ref, err := OpenAccountRefWithSources(t.Context(), accounts.CodexStore{Dir: t.TempDir()}, agentclaude.Store{Dir: t.TempDir()}, client, []OAuthAccountSource{store})
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Now()
	ref.collectionNow = func() time.Time { return clock }
	server := Server{AccountRef: ref, AdminToken: "admin", AccountImportToken: "import", SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))}
	handler := server.Handler()
	request := func(payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/_subrouter/account-import", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer import")
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "100.64.0.2:3000"
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		return recorder
	}
	session := qwensubscription.QuotaSession{Version: 2, AccessToken: "quota-secret", ExpiresAt: time.Now().Add(15 * time.Minute), Cookies: []qwensubscription.QuotaCookie{{Name: "refresh_token", Value: "initial-cookie", Domain: "auth.qwen.ai", Path: "/", Secure: true, HTTPOnly: true}}, Subject: "forged", Email: "forged@example.test"}
	encoded, _ := json.Marshal(session)
	response := request(fmt.Sprintf(`{"provider":"qwen-oauth","qwen_subscription":{"label":"work","quota_session":%s}}`, encoded))
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), "quota-secret") {
		t.Fatalf("quota enrollment HTTP %d: %s", response.Code, response.Body.String())
	}
	response = request(fmt.Sprintf(`{"provider":"qwen-oauth","qwen_subscription":{"label":"work","quota_session":%s}}`, encoded))
	if response.Code != http.StatusOK || refreshes.Load() != 1 {
		t.Fatal("protected import retry rotated original grant", response.Code, refreshes.Load())
	}
	forged := strings.Replace(string(encoded), `"version":2`, `"version":2,"enrollment_fingerprint":"client-forged"`, 1)
	response = request(fmt.Sprintf(`{"provider":"qwen-oauth","qwen_subscription":{"label":"work","quota_session":%s}}`, forged))
	if response.Code != http.StatusBadRequest || refreshes.Load() != 1 {
		t.Fatal("client supplied internal enrollment fingerprint", response.Code)
	}
	statuses := ref.UsageStatusesFresh(t.Context())
	if len(statuses) != 1 || !statuses[0].AuthValid || !statuses[0].QuotaUsageKnown || len(statuses[0].Windows) != 1 || statuses[0].Windows[0].UsedPercent != 37.5 {
		t.Fatalf("weekly status was not published: %+v", statuses)
	}
	current, err := store.ListAccounts(t.Context())
	if err != nil || len(current) != 1 || current[0].CredentialIdentity() != acct.CredentialIdentity() {
		t.Fatal("quota enrollment rotated or replaced inference")
	}
	// Expired optional telemetry reports login-needed without disabling the
	// OAuth inference account. Do not reinterpret this as an auth failure.
	expired.Store(true)
	before := requests.Load()
	statuses = ref.UsageStatusesFresh(t.Context())
	if requests.Load() != before {
		t.Fatal("forced status bypassed collection cadence")
	}
	if len(statuses) != 1 || !statuses[0].AuthValid || !statuses[0].QuotaUsageKnown {
		t.Fatal("unobserved upstream revocation changed cached facts")
	}
	// The fixture revokes the remote session, not the locally saved token.
	// Discover that rejection at the next allowed collection, never by polling.
	clock = clock.Add(time.Hour)
	statuses = ref.UsageStatusesFresh(t.Context())
	if requests.Load() == before {
		t.Fatal("next allowed collection did not verify the remote session")
	}
	if len(statuses) != 1 || !statuses[0].AuthValid || statuses[0].Error != "" || statuses[0].QuotaStatus != "login needed" {
		t.Fatalf("quota expiry damaged account health: %+v", statuses)
	}
	response = request(`{"provider":"qwen-oauth","qwen_subscription":{"label":"work","remove_quota":true}}`)
	if response.Code != http.StatusOK {
		t.Fatal("quota logout failed", response.Code)
	}

	response = request(fmt.Sprintf(`{"provider":"qwen-oauth","qwen_subscription":{"label":"work","quota_session":%s,"credential":{"access_token":"mixed"}}}`, encoded))
	if response.Code != http.StatusBadRequest {
		t.Fatal("mixed telemetry/inference mutation accepted")
	}
}

func TestQwenQuotaReadKeepsUsageStatusSnapshot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	qwen := qwensubscription.Store{Dir: t.TempDir()}
	oauth, err := qwen.SaveManagedCredential("work", qwensubscription.CredentialInfo{AccessToken: "inference-access", RefreshToken: "inference-refresh", Subject: "owner", Email: "owner@example.test", MemberType: "plus", ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		headers := make(http.Header)
		body := `{}`
		switch {
		case r.URL.String() == "https://auth.qwen.ai/api/v2/auths/refresh":
			headers.Add("Set-Cookie", "refresh_token=rotated-cookie; Path=/; Secure; HttpOnly")
			body = `{"success":true,"data":{"access_token":"quota-secret","expires_in":900}}`
		case r.URL.String() == "https://auth.qwen.ai/api/oauth/userinfo":
			body = `{"sub":"owner","email":"owner@example.test","member_type":"plus"}`
		case r.URL.Host == "auth.qwen.ai" && r.URL.Path == "/api/v2/auths/":
			body = `{"success":true,"data":{"id":"web-owner","email":"owner@example.test"}}`
		case r.URL.Host == "sg-entitlement.qwen.com":
			data, _ := json.Marshal(map[string]any{"success": true, "data": map[string]any{"remainingPercent": 62.5, "resetAt": time.Now().Add(72 * time.Hour).UnixMilli()}})
			body = string(data)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: headers, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	if err := qwen.EnrollQuota(t.Context(), client, "work", qwensubscription.QuotaSession{Version: 2, Cookies: []qwensubscription.QuotaCookie{{Name: "refresh_token", Value: "initial-cookie", Domain: "auth.qwen.ai", Path: "/", Secure: true, HTTPOnly: true}}}); err != nil {
		t.Fatal(err)
	}
	store := accounts.CodexStore{Dir: t.TempDir()}
	if _, _, err := store.AddProviderAPIKey(accounts.ProviderQwenToken, "token", "sk-qwen-token"); err != nil {
		t.Fatal(err)
	}
	ref, err := OpenAccountRefWithSources(t.Context(), store, agentclaude.Store{Dir: t.TempDir()}, client, []OAuthAccountSource{qwen})
	if err != nil {
		t.Fatal(err)
	}
	var token accounts.Account
	loaded, _ := ref.Snapshot()
	for _, account := range loaded {
		if account.Provider == accounts.ProviderQwenToken {
			token = account
		}
	}
	// The last full sweep saw the Token Plan account healthy.
	ref.usageStatusCache = []AccountUsageStatus{{
		AccountStatus: AccountStatus{ID: token.ID, Provider: token.Provider, AuthMode: token.AuthMode, AuthChecked: true, AuthValid: true},
		Windows:       []accounts.UsageWindow{{Name: "5h", UsedPercent: 96}}, UsageFetchedAt: time.Now(),
	}}
	ref.usageStatusAt = time.Now()

	// The background score refresh reads Qwen subscription quota between sweeps.
	if _, err := ref.fetchAccountUsageWindowsLive(t.Context(), client, oauth); err != nil {
		t.Fatal(err)
	}

	server := Server{AccountRef: ref, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))}
	checkSnapshot := func(when string) {
		t.Helper()
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status?snapshot=1", nil))
		var rows []AccountUsageStatus
		if err := json.Unmarshal(response.Body.Bytes(), &rows); err != nil {
			t.Fatalf("HTTP %d: %s", response.Code, response.Body.String())
		}
		for _, row := range rows {
			if row.ID == token.ID {
				if !row.AuthValid || len(row.Windows) != 1 {
					t.Fatalf("%s: qwen-token row = auth_valid %v windows %+v, want the last sweep's healthy row", when, row.AuthValid, row.Windows)
				}
				return
			}
		}
		t.Fatalf("%s: snapshot = %+v, want the qwen-token row", when, rows)
	}
	checkSnapshot("after quota read")
	// The score refresh then republishes the OAuth accounts it scored.
	ref.usageWindows = map[string]usageWindowsEntry{oauth.ID + "\x00" + string(oauth.Provider): {windows: []accounts.UsageWindow{{Name: "weekly", UsedPercent: 37.5}}, at: time.Now()}}
	ref.RefreshUsageStatusSnapshotFromWindows(selectacct.Score{AccountID: oauth.ID, Provider: oauth.Provider, Fresh: true})
	checkSnapshot("after score republish")
}
