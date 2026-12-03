package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

func TestOpenAIAPIRecoveryAcrossOperations(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/v1/chat/completions"} {
		for _, tc := range []struct {
			name   string
			status int
			body   string
			held   bool
		}{
			{"credits", 429, `{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted"}}`, true},
			{"throttle", 429, `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`, false},
			{"invalid key", 403, `{"error":{"code":"invalid_api_key"}}`, true},
			{"capacity", 503, `{"error":{"type":"server_error"}}`, false},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				var attempts []string
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					attempts = append(attempts, r.Header.Get("Authorization"))
					if r.URL.Path != path {
						t.Errorf("path=%s", r.URL.Path)
					}
					body, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(body), "Reply OK.") {
						t.Error("lost replay body")
					}
					if r.Header.Get("Authorization") == "Bearer first" {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(tc.status)
						io.WriteString(w, tc.body)
						return
					}
					io.WriteString(w, `{"id":"response_ok","status":"completed","output":[]}`)
				}))
				defer up.Close()
				pool := []accounts.Account{{ID: "apikey:first", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "first"}, {ID: "apikey:second", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "second"}}
				sessions := newSessionStore(t)
				if _, err := sessions.Put("codex", "contract", pool[0].ID, ""); err != nil {
					t.Fatal(err)
				}
				scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
				server := Server{Accounts: pool, Sessions: sessions, SchedulerRef: scheduler, APIUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 4096}
				req := httptest.NewRequest("POST", path, strings.NewReader(`{"model":"gpt-test","input":"Reply OK.","messages":[{"role":"user","content":"Reply OK."}]}`))
				req.Header.Set("X-Subrouter-Session", "contract")
				rec := httptest.NewRecorder()
				server.Handler().ServeHTTP(rec, req)
				if rec.Code != 200 || !reflect.DeepEqual(attempts, []string{"Bearer first", "Bearer second"}) {
					t.Fatalf("status=%d attempts=%v body=%s", rec.Code, attempts, rec.Body.String())
				}
				if got := scheduler.Get().Exhausted(pool[0].Provider, pool[0].ID); got != tc.held {
					t.Fatalf("held=%v want%v", got, tc.held)
				}
			})
		}
	}
}

func TestPlatformChatCompletionsStaysInAPIKeyPool(t *testing.T) {
	for _, sticky := range []string{"apikey:platform", "subscription"} {
		t.Run(sticky, func(t *testing.T) {
			const refusal = `{"error":{"code":"rate_limit_exceeded"}}`
			var upstreams []string
			sessions := newSessionStore(t)
			if _, err := sessions.Put("codex", "platform-chat", sticky, ""); err != nil {
				t.Fatal(err)
			}
			server := Server{
				Accounts: []accounts.Account{
					{ID: "apikey:platform", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "platform-key"},
					{ID: "subscription", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "subscription-fixture"},
				},
				Sessions:      sessions,
				SchedulerRef:  selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
				APIUpstream:   mustParseURL(t, "http://platform.example"),
				CodexUpstream: mustParseURL(t, "http://subscription.example"),
				MaxBodyBytes:  4096,
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					upstreams = append(upstreams, req.URL.Host)
					status, body := http.StatusOK, `{"choices":[]}`
					if req.URL.Host == "platform.example" {
						status, body = http.StatusTooManyRequests, refusal
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
				}),
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-test","messages":[]}`))
			req.Header.Set("X-Subrouter-Session", "platform-chat")
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)
			if !reflect.DeepEqual(upstreams, []string{"platform.example"}) || rec.Code != http.StatusTooManyRequests || rec.Body.String() != refusal {
				t.Fatalf("upstreams=%v status=%d body=%s", upstreams, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestOpenAIAPIRequestErrorsDoNotFailOver(t *testing.T) {
	for _, code := range []string{"model_not_found", "permission_denied", "invalid_request_error"} {
		t.Run(code, func(t *testing.T) {
			calls := 0
			body := fmt.Sprintf(`{"error":{"code":%q}}`, code)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("X-Request-ID", "req_original")
				w.WriteHeader(403)
				io.WriteString(w, body)
			}))
			defer up.Close()
			server := Server{Accounts: []accounts.Account{{ID: "apikey:a", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "a"}, {ID: "apikey:b", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "b"}}, Sessions: newSessionStore(t), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), APIUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 4096}
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-test","messages":[]}`))
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)
			if calls != 1 || rec.Code != 403 || rec.Body.String() != body || rec.Header().Get("X-Request-ID") != "req_original" {
				t.Fatalf("calls=%d response=%d %s", calls, rec.Code, rec.Body.String())
			}
			for _, a := range server.Accounts {
				if server.SchedulerRef.Get().Exhausted(a.Provider, a.ID) {
					t.Fatalf("model/request error poisoned %s", a.ID)
				}
			}
		})
	}
}

func TestRecoveryEligibilityCoversCredentialModesAndOperations(t *testing.T) {
	cases := []struct {
		provider accounts.Provider
		mode     accounts.AuthMode
		path     string
		want     bool
	}{
		{accounts.ProviderCodex, accounts.AuthModeAPIKey, "/v1/responses", true},
		{accounts.ProviderCodex, accounts.AuthModeAPIKey, "/v1/chat/completions", true},
		{accounts.ProviderCodex, accounts.AuthModeOAuth, "/v1/chat/completions", false},
		{accounts.ProviderCodex, accounts.AuthModeOAuth, "/v1/responses", true},
		{accounts.ProviderClaude, accounts.AuthModeAPIKey, "/v1/messages", true},
		{accounts.ProviderClaude, accounts.AuthModeOAuth, "/v1/messages", true},
		{accounts.ProviderAntigravity, accounts.AuthModeOAuth, "/v1internal:streamGenerateContent", true},
	}
	// Real registry route/auth/failure coverage lives in
	// TestRegisteredProviderRecoveryThroughHandler, with independent fixtures.

	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s/%s/%s", tc.provider, tc.mode, tc.path), func(t *testing.T) {
			req := httptest.NewRequest("POST", tc.path, strings.NewReader(`{}`))
			got := recoveryEligibilityFor(tc.provider, tc.mode, req, true, false, false, false)
			if got.Allowed != tc.want {
				t.Fatalf("decision=%+v wantallowed=%v", got, tc.want)
			}
		})
	}
}

func TestRecoveryEligibilityKeepsCallerRestrictions(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		forced, leased, broker, body bool
		noRetry                      string
		want                         string
	}{
		{name: "pin", forced: true, body: true, want: "account_pinned"},
		{name: "lease", leased: true, body: true, want: "credential_lease"},
		{name: "broker", broker: true, body: true, want: "broker_owned"},
		{name: "unbuffered body", want: "body_not_replayable"},
		{name: "no retry", body: true, noRetry: "1", want: "caller_no_retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{}`))
			req.Header.Set(subrouterNoRetryHeader, tc.noRetry)
			got := recoveryEligibilityFor(accounts.ProviderCodex, accounts.AuthModeAPIKey, req, tc.body, tc.forced, tc.leased, tc.broker)
			if got.Allowed || got.Reason != tc.want {
				t.Fatalf("decision=%+v", got)
			}
		})
	}
}

func TestLogicalRecoveryBudgetBoundsHandlerReentry(t *testing.T) {
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		io.WriteString(w, `{"id":"ok","status":"completed","output":[]}`)
	}))
	defer up.Close()
	server := Server{Accounts: []accounts.Account{{ID: "apikey:a", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "a"}}, Sessions: newSessionStore(t), APIUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 4096}
	shared := withRecoveryBudget(t.Context(), 2)
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-test","input":"Reply OK."}`)).WithContext(shared)
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if i < 2 && rec.Code != 200 {
			t.Fatalf("initial request failed: %d %s", rec.Code, rec.Body.String())
		}
		if i == 2 && rec.Code != 502 {
			t.Fatalf("spent budget response=%d %s", rec.Code, rec.Body.String())
		}
	}
	if calls != 2 {
		t.Fatalf("physical sends=%d want2", calls)
	}
}

func TestLogicalRecoveryKeepsLastProviderRefusalAtSendLimit(t *testing.T) {
	const refusal = `{"error":{"code":"rate_limit_exceeded"}}`
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			io.WriteString(w, `{"id":"ok","status":"completed","output":[]}`)
			return
		}
		w.Header().Set("X-Request-ID", "req_last_rate_limit")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, refusal)
	}))
	defer up.Close()
	server := Server{
		Accounts: []accounts.Account{
			{ID: "apikey:a", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "a"},
			{ID: "apikey:b", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "b"},
		},
		Sessions: newSessionStore(t), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)),
		APIUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 4096,
	}
	shared := withRecoveryBudget(t.Context(), 2)
	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-test","input":"Reply OK."}`)).WithContext(shared)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := send(); rec.Code != http.StatusOK {
		t.Fatalf("first response = %d %s", rec.Code, rec.Body)
	}
	rec := send()
	if calls != 2 || rec.Code != http.StatusTooManyRequests || rec.Body.String() != refusal || rec.Header().Get("X-Request-ID") != "req_last_rate_limit" {
		t.Fatalf("upstream calls = %d, final response = %d %v %s", calls, rec.Code, rec.Header(), rec.Body)
	}
}

func TestLogicalRecoveryBudgetCountsDirectProviderSends(t *testing.T) {
	for _, name := range []string{"azure", "fable"} {
		t.Run(name, func(t *testing.T) {
			body := []byte(`{"model":"fable","messages":[]}`)
			calls := 0
			transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}, nil
			})
			server := Server{Transport: transport, ClaudeFableAPIKey: "test-key", ClaudeUpstream: mustParseURL(t, "https://example.test")}
			ctx := withRecoveryBudget(t.Context(), 1)
			send := func() (*http.Response, error) {
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(body))).WithContext(ctx)
				if name == "azure" {
					return server.azureCodexRoundTrip(ctx, transport, req, body, "fixture")
				}
				return server.claudeFableAPIKeyResponse(req, body)
			}
			if res, err := send(); err != nil || res.StatusCode != http.StatusOK {
				t.Fatalf("first send = %v, %v", res, err)
			}
			if _, err := send(); err != errRecoveryBudgetExhausted || calls != 1 {
				t.Fatalf("spent budget: err=%v calls=%d", err, calls)
			}
		})
	}
}

func TestProviderFailureEvidenceSeparatesThrottleAndCredit(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		kind       recoveryKind
		held       bool
	}{
		{"http throttle", `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`, 429, recoveryThrottle, false},
		{"event throttle", `{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded"}}}`, 200, recoveryThrottle, false},
		{"http credit", `{"error":{"code":"credit_balance_exhausted"}}`, 429, recoveryCredit, true},
		{"event credit", `{"type":"response.failed","response":{"error":{"code":"credit_balance_exhausted"}}}`, 200, recoveryCredit, true},
		{"model access", `{"error":{"code":"permission_denied"}}`, 403, recoveryModel, false},
		{"malformed request", `{"error":{"type":"invalid_request_error"}}`, 400, recoveryRequest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := classifyProviderFailure(accounts.ProviderCodex, accounts.AuthModeAPIKey, "gpt-test", tc.status, make(http.Header), []byte(tc.body))
			if d.Kind != tc.kind || d.holdsCredential() != tc.held {
				t.Fatalf("decision=%+v", d)
			}
			if tc.kind == recoveryRequest && d.allowsAlternate() {
				t.Fatal("request error allows alternate")
			}
		})
	}
}

func TestOpenAIAPICapacityUsesOneAlternateWithoutQuotaMarks(t *testing.T) {
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("X-Request-ID", "req_last_capacity")
		w.WriteHeader(503)
		io.WriteString(w, `{"error":{"type":"server_error"}}`)
	}))
	defer up.Close()
	var pool []accounts.Account
	for i := 0; i < 10; i++ {
		pool = append(pool, accounts.Account{ID: fmt.Sprint("apikey:", i), Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: fmt.Sprint(i)})
	}
	scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	server := Server{Accounts: pool, Sessions: newSessionStore(t), SchedulerRef: scheduler, APIUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 4096}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-test","messages":[]}`))
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if calls != 2 || rec.Code != 503 || rec.Header().Get("X-Request-ID") != "req_last_capacity" {
		t.Fatalf("physicalcalls=%d response=%d %s", calls, rec.Code, rec.Body.String())
	}
	for _, a := range pool {
		if scheduler.Get().Exhausted(a.Provider, a.ID) {
			t.Fatalf("provider capacity poisoned %s", a.ID)
		}
	}
}

func TestKimiFailureEvidenceSeparatesQuotaConcurrencyAndPermissions(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		status        int
		kind          recoveryKind
		scope         recoveryScope
		held          bool
	}{
		{"monthly", "You've reached your monthly usage limit for this billing cycle.", 403, recoveryQuota, recoveryAccountScope, true},
		{"weekly", "You've reached your weekly (7-day) usage limit.", 403, recoveryQuota, recoveryAccountScope, true},
		{"session", "You've reached your 5-hour usage limit.", 403, recoveryQuota, recoveryAccountScope, true},
		{"concurrent", "You've reached your concurrent request limit.", 403, recoveryThrottle, recoveryRequestScope, false},
		{"request rate", "Try again later.", 429, recoveryThrottle, recoveryRequestScope, false},
		{"permission", "This request is not permitted.", 403, recoveryRequest, recoveryRequestScope, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"error":{"message":%q}}`, tc.message))
			d := classifyProviderFailure(accounts.ProviderKimi, accounts.AuthModeOAuth, "kimi-for-coding", tc.status, make(http.Header), body)
			if d.Kind != tc.kind || d.Scope != tc.scope || d.holdsCredential() != tc.held {
				t.Fatalf("decision=%+v", d)
			}
		})
	}
}

func TestRecoveryOutcomeResetsBetweenInnerRequests(t *testing.T) {
	ctx := withRecoveryBudget(t.Context(), 2)
	noteRecoveryOutcome(ctx, recoveryDecision{Kind: recoveryCredit, Scope: recoveryCredentialScope, Action: recoveryAlternate, Evidence: "provider_error_code"})
	if d, ok := recoveryOutcome(ctx); !ok || !d.allowsAlternate() {
		t.Fatal("missing account refusal")
	}
	clearRecoveryOutcome(ctx)
	if _, ok := recoveryOutcome(ctx); ok {
		t.Fatal("previous provider refusal survived a new inner preflight failure")
	}
}

func TestOpenAIAPIStreamFailureBeforeOutputCanFailOver(t *testing.T) {
	for _, code := range []string{"credit_balance_exhausted", "rate_limit_exceeded"} {
		t.Run(code, func(t *testing.T) {
			var attempts []string
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := r.Header.Get("Authorization")
				attempts = append(attempts, key)
				w.Header().Set("Content-Type", "text/event-stream")
				if key == "Bearer first" {
					fmt.Fprintf(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":%q}}}\n\n", code)
					return
				}
				io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
			}))
			defer up.Close()
			scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
			sessions := newSessionStore(t)
			_, _ = sessions.Put("codex", "stream", "apikey:first", "")
			server := Server{Accounts: []accounts.Account{{ID: "apikey:first", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "first"}, {ID: "apikey:second", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "second"}}, Sessions: sessions, SchedulerRef: scheduler, APIUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 4096}
			req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-test","input":"Reply OK.","stream":true}`))
			req.Header.Set("X-Subrouter-Session", "stream")
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)
			if rec.Code != 200 || !reflect.DeepEqual(attempts, []string{"Bearer first", "Bearer second"}) || !strings.Contains(rec.Body.String(), "response.completed") || strings.Contains(rec.Body.String(), code) {
				t.Fatalf("status=%d attempts=%v body=%s", rec.Code, attempts, rec.Body.String())
			}
			if held := scheduler.Get().Exhausted(accounts.ProviderCodex, "apikey:first"); held != (code == "credit_balance_exhausted") {
				t.Fatalf("held=%v code=%s", held, code)
			}
			if assignment, _ := sessions.Get("codex", "stream"); assignment.AccountID != "apikey:second" {
				t.Fatalf("sticky=%+v", assignment)
			}
		})
	}
}

func TestOpenAIAPIStreamFailureAfterOutputIsNeverReplayed(t *testing.T) {
	const body = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"visible\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"credit_balance_exhausted\"}}}\n\n"
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, body)
	}))
	defer up.Close()
	sessions := newSessionStore(t)
	_, _ = sessions.Put("codex", "visible", "apikey:a", "")
	server := Server{Accounts: []accounts.Account{{ID: "apikey:a", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "a"}, {ID: "apikey:b", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "b"}}, Sessions: sessions, APIUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 4096}
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-test","input":"Reply OK.","stream":true}`))
	req.Header.Set("X-Subrouter-Session", "visible")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if calls != 1 || rec.Body.String() != body {
		t.Fatalf("calls=%d body=%s", calls, rec.Body.String())
	}
	if assignment, _ := sessions.Get("codex", "visible"); assignment.AccountID != "apikey:a" {
		t.Fatalf("failed stream changed sticky=%+v", assignment)
	}
}

func TestLogicalRecoveryCatalogDoesNotSpendInferenceBudget(t *testing.T) {
	calls := 0
	account := accounts.Account{ID: "apikey:a", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey}
	attempt := &upstreamAttempt{account: account, provider: account.Provider}
	transport := recoveryPhysicalTransport{attempt: attempt, base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
	})}
	ctx := withRecoveryBudget(t.Context(), 1)
	noteRecoveryOutcome(ctx, recoveryDecision{Kind: recoveryCredit, Scope: recoveryCredentialScope, Action: recoveryAlternate, Evidence: "initial"})
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest("GET", "/v1/models", nil).WithContext(ctx)
		response, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
	}
	if decision, _ := recoveryOutcome(ctx); decision.Evidence != "initial" {
		t.Fatal("catalog overwrote inference outcome")
	}
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{}`)).WithContext(ctx)
	response, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if calls != 4 {
		t.Fatalf("physical calls=%d want4", calls)
	}
	if _, err := transport.RoundTrip(req); err != errRecoveryBudgetExhausted {
		t.Fatalf("second inference error=%v", err)
	}
}

func TestAPIBillingFailureCannotHoldReplacementCredential(t *testing.T) {
	for _, provider := range []accounts.Provider{accounts.ProviderCodex, accounts.ProviderOpenRouter, accounts.ProviderDeepSeek} {
		t.Run(string(provider), func(t *testing.T) {
			old := accounts.Account{ID: "key:a", Provider: provider, AuthMode: accounts.AuthModeAPIKey, Token: "old"}
			replacement := old
			replacement.Token = "replacement"
			ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{replacement}, nil)
			scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
			server := Server{AccountRef: ref, SchedulerRef: scheduler}
			status := 429
			if provider == accounts.ProviderDeepSeek {
				status = 402
			}
			body := []byte(`{"error":{"code":"credit_balance_exhausted","type":"insufficient_quota"}}`)
			server.markAccountExhaustedFromResponseBodyForAccount(old, "gpt-test", status, make(http.Header), body)
			if scheduler.Get().ForModel("gpt-test").Exhausted(provider, old.ID) {
				t.Fatal("late billing refusal held replacement")
			}
			server.markAccountExhaustedFromResponseBodyForAccount(replacement, "gpt-test", status, make(http.Header), body)
			if _, held := scheduler.CreditExhaustedUntil(provider, old.ID, time.Now()); !held {
				t.Fatal("current billing refusal did not retain a credit-specific hold")
			}
		})
	}
}

func TestHandlerNoRetryAuthoritySurvivesOutboundHeaderScrubbing(t *testing.T) {
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get(subrouterNoRetryHeader) != "" {
			t.Error("local retry control leaked upstream")
		}
		if calls == 1 {
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted"}}`)
			return
		}
		io.WriteString(w, `{"status":"completed"}`)
	}))
	defer up.Close()
	server := Server{Accounts: []accounts.Account{{ID: "apikey:a", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "a"}, {ID: "apikey:b", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "b"}}, Sessions: newSessionStore(t), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), APIUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 4096}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"gpt-test","messages":[]}`))
	req.Header.Set(subrouterNoRetryHeader, "1")
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if calls != 1 || rec.Code != 429 {
		t.Fatalf("no-retry request made%d calls, status=%d body=%s", calls, rec.Code, rec.Body.String())
	}
}

func TestLogicalRecoveryKeepsNoRetryAfterInnerReentry(t *testing.T) {
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get(subrouterNoRetryHeader) != "" {
			t.Error("retry authority forwarded upstream")
		}
		io.WriteString(w, `{"status":"completed"}`)
	}))
	defer up.Close()
	server := Server{Accounts: []accounts.Account{{ID: "apikey:a", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "a"}}, Sessions: newSessionStore(t), APIUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 4096}
	shared := withRecoveryBudget(t.Context(), 6)
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-test","input":"Reply OK."}`)).WithContext(shared)
		if i == 0 {
			req.Header.Set(subrouterNoRetryHeader, "1")
		}
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if i == 0 && rec.Code != 200 {
			t.Fatalf("initialsend=%d", rec.Code)
		}
		if i == 1 && rec.Code != 502 {
			t.Fatalf("reentrysend=%d", rec.Code)
		}
	}
	if calls != 1 {
		t.Fatalf("logical NoRetry made%d physical sends", calls)
	}
	outer := httptest.NewRequest("POST", "/v1/messages", nil).WithContext(shared)
	if recoveryMaySwitchRoute(outer) {
		t.Fatal("header-free adapter reentry regained alternate authority")
	}
}

func TestCapturedRecoveryAuthorityCannotBeWidened(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		forced, leased, broker bool
	}{
		{name: "pin", forced: true}, {name: "lease", leased: true}, {name: "broker", broker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := captureRecoveryAuthority(withRecoveryBudget(t.Context(), 6), false, tc.forced, tc.leased, tc.broker)
			ctx = captureRecoveryAuthority(ctx, false, false, false, false)
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{}`)).WithContext(ctx)
			if d := recoveryEligibilityFor(accounts.ProviderCodex, accounts.AuthModeAPIKey, req, true, false, false, false); d.Allowed {
				t.Fatalf("captured %s authority widened", tc.name)
			}
			if recoveryMaySwitchRoute(req) {
				t.Fatalf("captured %s allowed a route switch", tc.name)
			}
		})
	}
}

func TestFailureClassificationUsesCapturedModeDuringPublication(t *testing.T) {
	acct := accounts.Account{ID: "apikey:one", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "fixture"}
	store := accounts.CodexStore{Dir: t.TempDir()}
	ref := NewAccountRef(store, []accounts.Account{acct}, nil)
	server := Server{AccountRef: ref}
	guard, err := lockAccountImportTransaction(t.Context(), store.StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	if err := advanceAccountDiskGeneration(store.StoreDir()); err != nil {
		t.Fatal(err)
	}
	ref.installMu.Lock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx)
	resp := &http.Response{StatusCode: 429, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":"insufficient_quota"}}`)), Request: req}
	retry := usageLimitRetryTransport{server: &server, provider: acct.Provider, account: acct.ID, path: "/v1/chat/completions", attempt: &upstreamAttempt{account: acct}}
	done := make(chan struct{})
	go func() { retry.responseUsageLimited(resp); close(done) }()
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Error("cancelled error classification blocked on credential reload despite known attempt auth mode")
	}
	ref.installMu.Unlock()
	guard.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("classification did not finish after releasing fixture lock")
	}
}

func TestFailureClassificationUsesAddressedAuthModeAfterMixedRetry(t *testing.T) {
	for _, tc := range []struct {
		initial, current accounts.AuthMode
		want             bool
	}{{accounts.AuthModeOAuth, accounts.AuthModeAPIKey, true}, {accounts.AuthModeAPIKey, accounts.AuthModeOAuth, false}} {
		t.Run(string(tc.initial)+"-to-"+string(tc.current), func(t *testing.T) {
			initial := accounts.Account{ID: "initial", Provider: accounts.ProviderCodex, AuthMode: tc.initial, Token: "first"}
			current := accounts.Account{ID: "current", Provider: accounts.ProviderCodex, AuthMode: tc.current, Token: "second"}
			server := Server{Accounts: []accounts.Account{initial, current}}
			attempt := &upstreamAttempt{server: &server, account: initial, addressed: current}
			retry := usageLimitRetryTransport{server: &server, provider: accounts.ProviderCodex, account: initial.ID, path: "/v1/responses", attempt: attempt}
			response := &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"type":"server_error"}}`))}
			limited, exhausted, credentialFailure, err := retry.responseUsageLimited(response)
			if err != nil || limited != tc.want || exhausted || credentialFailure {
				t.Fatalf("limited=%v exhausted=%v credentialFailure=%v err=%v", limited, exhausted, credentialFailure, err)
			}
		})
	}
}

func TestAttemptKeepsPreparedModeWhenAccountChangesBeforeSend(t *testing.T) {
	original := accounts.Account{ID: "oauth", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "oauth-token"}
	selected := accounts.Account{ID: "api", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "selected-key"}
	replacement := selected
	replacement.AuthMode = accounts.AuthModeOAuth
	replacement.Token = "replacement-grant"
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{original, replacement}, nil)
	server := Server{AccountRef: ref, APIUpstream: mustParseURL(t, "http://127.0.0.1"), Upstream: mustParseURL(t, "http://127.0.0.1")}
	req := httptest.NewRequest("POST", "http://127.0.0.1/v1/responses", strings.NewReader(`{}`))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(`{}`)), nil }
	a := &upstreamAttempt{server: &server, provider: accounts.ProviderCodex, account: original, path: "/v1/responses", getBody: req.GetBody}
	prepared, err := a.replay(req, &selected)
	if err != nil {
		t.Fatal(err)
	}
	response, err := a.send(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"type":"server_error"}}`)), Request: r}, nil
	}), prepared, accounts.Account{ID: selected.ID, Provider: selected.Provider, CredentialVersion: selected.CredentialIdentity()})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if got := a.currentAuthMode(); got != accounts.AuthModeAPIKey {
		t.Fatalf("prepared key classified using mode=%s after replacement", got)
	}
}

type recoveryObservedBody struct {
	io.Reader
	closed bool
}

func (b *recoveryObservedBody) Close() error { b.closed = true; return nil }

func TestRecoveryBudgetRefusalClosesPreparedBody(t *testing.T) {
	ctx := withRecoveryBudget(t.Context(), 1)
	if !consumeRecoverySend(ctx) {
		t.Fatal("initial send budget missing")
	}
	body := &recoveryObservedBody{Reader: strings.NewReader(`{}`)}
	req := httptest.NewRequest("POST", "/v1/responses", nil).WithContext(ctx)
	req.Body = body
	calls := 0
	transport := recoveryPhysicalTransport{base: roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, nil }), attempt: &upstreamAttempt{}}
	_, err := transport.RoundTrip(req)
	if err != errRecoveryBudgetExhausted || calls != 0 || !body.closed {
		t.Fatalf("err=%v calls=%d bodyclosed=%v", err, calls, body.closed)
	}
}
