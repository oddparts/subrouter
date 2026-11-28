package proxy

import (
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

func TestClaudeBillingRecoveryReachesFundedThird(t *testing.T) {
	for _, identified := range []bool{false, true} {
		t.Run(fmt.Sprint("identified=", identified), func(t *testing.T) {
			var attempts []string
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := r.Header.Get("X-Api-Key")
				attempts = append(attempts, key)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Request-Id", "req_"+key)
				if key != "key-c" {
					w.WriteHeader(400)
					io.WriteString(w, anthropicCreditBalanceBody)
					return
				}
				io.WriteString(w, `{"id":"msg_ok","type":"message","content":[],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
			}))
			defer up.Close()
			pool := []accounts.Account{{ID: "claude:a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "key-a"}, {ID: "claude:b", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "key-b"}, {ID: "claude:c", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "key-c"}}
			sessions := newSessionStore(t)
			if _, err := sessions.Put("claude", "billing", pool[0].ID, ""); err != nil {
				t.Fatal(err)
			}
			scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
			server := Server{Accounts: pool, Sessions: sessions, SchedulerRef: scheduler, ClaudeUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 4096}
			body := `{"model":"claude-sonnet-5-5","max_tokens":8,"messages":[{"role":"user","content":"Reply OK."}]}`
			if identified {
				body = claudeCodeIdentityBody
			}
			req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
			req.Header.Set("X-Subrouter-Session", "billing")
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)
			if rec.Code != 200 || !reflect.DeepEqual(attempts, []string{"key-a", "key-b", "key-c"}) {
				t.Fatalf("status=%d attempts=%v body=%s", rec.Code, attempts, rec.Body.String())
			}
			for _, id := range []string{"claude:a", "claude:b"} {
				if _, held := scheduler.CreditExhaustedUntil(accounts.ProviderClaude, id, time.Now()); !held {
					t.Errorf("spent key %s lost its hold", id)
				}
			}
			assignment, _ := sessions.Get("claude", "billing")
			if assignment.AccountID != "claude:c" {
				t.Fatalf("sticky=%+v", assignment)
			}
		})
	}
}

func TestClaudeBillingHoldIgnoresReplacedCredential(t *testing.T) {
	old := accounts.Account{ID: "claude:a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "old"}
	current := old
	current.Token = "replacement"
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{current}, nil)
	scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	server := Server{AccountRef: ref, SchedulerRef: scheduler}
	server.markClaudeCreditExhaustedForAccount(old)
	if _, held := scheduler.CreditExhaustedUntil(accounts.ProviderClaude, old.ID, time.Now()); held {
		t.Fatal("old billing refusal held replacement")
	}
	server.markClaudeCreditExhaustedForAccount(current)
	until, held := scheduler.CreditExhaustedUntil(accounts.ProviderClaude, current.ID, time.Now())
	if !held {
		t.Fatal("current billing refusal not held")
	}
	server.markClaudeCreditExhaustedForAccount(old)
	if got, held := scheduler.CreditExhaustedUntil(accounts.ProviderClaude, current.ID, time.Now()); !held || !got.Equal(until) {
		t.Fatal("old response changed a newer hold")
	}
}

func TestClaudeBillingGiveUpPreservesProviderResponse(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		t.Run(fmt.Sprint("pinned=", pinned), func(t *testing.T) {
			attempts := 0
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts++
				w.Header().Set("Request-Id", "req_last")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(400)
				io.WriteString(w, anthropicCreditBalanceBody)
			}))
			defer up.Close()
			server := Server{Accounts: []accounts.Account{{ID: "claude:a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "a"}, {ID: "claude:b", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "b"}}, Sessions: newSessionStore(t), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), ClaudeUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 4096}
			req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(claudeCodeIdentityBody))
			req.Header.Set("X-Subrouter-Session", "all-spent")
			if pinned {
				req.Header.Set("X-Subrouter-Account-ID", "claude:a")
			}
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, req)
			wantAttempts := 2
			if pinned {
				wantAttempts = 1
			}
			if attempts != wantAttempts || rec.Code != 400 || rec.Body.String() != anthropicCreditBalanceBody || rec.Header().Get("Request-Id") != "req_last" {
				t.Fatalf("attempts=%d response=%d %v %s", attempts, rec.Code, rec.Header(), rec.Body.String())
			}
			if rec.Header().Get("X-Subrouter-Error") == "claude_request_credit_refusal" {
				t.Fatal("billing refusal was falsely called request policy")
			}
		})
	}
}

func TestClaudeKnownCreditHoldsRejectBeforeUpstream(t *testing.T) {
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		t.Error("known-held credential reached upstream")
		w.WriteHeader(400)
	}))
	defer up.Close()
	server := Server{Accounts: []accounts.Account{{ID: "claude:a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey, Token: "a"}}, Sessions: newSessionStore(t), SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), ClaudeUpstream: mustParseURL(t, up.URL), MaxBodyBytes: 4096}
	server.markClaudeCreditExhausted("claude:a")
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"Reply OK."}]}`))
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if calls != 0 || rec.Code != 503 {
		t.Fatalf("known-held pool made%d calls, status=%d body=%s", calls, rec.Code, rec.Body.String())
	}
}
