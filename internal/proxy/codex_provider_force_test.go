package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestForcedCodexProviderNeverFallsBackToSubscription(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		t.Run(map[bool]string{false: "accepted", true: "rejected"}[rejected], func(t *testing.T) {
			platformCalls := 0
			subscription := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("explicit Platform request reached the subscription pool")
			}))
			defer subscription.Close()
			platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				platformCalls++
				if r.Header.Get("Authorization") != "Bearer fixture-platform" {
					t.Error("Platform credential missing")
				}
				if rejected {
					http.Error(w, "fixture rejection", http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer platform.Close()
			s := Server{
				Accounts: []accounts.Account{
					{ID: "subscription", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture-subscription"},
					{ID: "apikey:platform", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeAPIKey, Token: "fixture-platform"},
				},
				Sessions:      newSessionStore(t),
				CodexUpstream: mustParseURL(t, subscription.URL),
				APIUpstream:   mustParseURL(t, platform.URL),
			}
			req := httptest.NewRequest(http.MethodPost, "/responses", strings.NewReader(`{"model":"fixture","input":"hello"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Subrouter-OpenAI", "force")
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			want := http.StatusOK
			if rejected {
				want = http.StatusBadRequest
			}
			if rec.Code != want || platformCalls != 1 {
				t.Fatalf("status=%d, platform calls=%d; want status %d and one platform call", rec.Code, platformCalls, want)
			}
		})
	}
}
