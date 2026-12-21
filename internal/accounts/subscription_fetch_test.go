package accounts

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
)

type subscriptionTransport func(*http.Request) (*http.Response, error)

func (f subscriptionTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSubscriptionReadersPreserveProviderDatesWithoutCookies(t *testing.T) {
	for _, test := range []struct {
		provider                              Provider
		path, body, status, renewal, currency string
	}{
		{ProviderCodex, "/backend-api/accounts/check/v5", `{"accounts":{"workspace":{"account":{"account_id":"workspace"},"subscription":{"has_active_subscription":true,"renews_at":"2027-01-20T06:17:06+00:00","expires_at":"2027-01-20T12:17:06+00:00","billing_period":"monthly","billing_currency":"CAD"},"last_active_subscription":{"will_renew":true}}}}`, "active", "2027-01-20T06:17:06Z", "CAD"},
		{ProviderClaude, "/api/oauth/profile", `{"account":{"uuid":"11111111-1111-4111-8111-111111111111"},"organization":{"uuid":"22222222-2222-4222-8222-222222222222","subscription_status":"active","subscription_created_at":"2026-08-26T04:09:09.997432Z","claude_code_trial_ends_at":null,"billing_type":"stripe_subscription"}}`, "active", "", ""},
		{ProviderKimi, "/apiv2/kimi.gateway.membership.v2.MembershipService/GetSubscription", `{"subscription":{"active":true,"currentStartTime":"2026-12-01T00:00:00Z","currentEndTime":"2027-01-01T00:00:00Z","nextBillingTime":"2027-01-01T00:00:00Z"}}`, "active", "2027-01-01T00:00:00Z", ""},
	} {
		t.Run(string(test.provider), func(t *testing.T) {
			jar, _ := cookiejar.New(nil)
			for _, host := range []string{"chatgpt.com", "api.anthropic.com", "www.kimi.com"} {
				u, _ := url.Parse("https://" + host)
				jar.SetCookies(u, []*http.Cookie{{Name: "sessionKey", Value: "fixture-cookie"}})
			}
			calls := 0
			client := &http.Client{Jar: jar, Transport: subscriptionTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Path != test.path || r.Header.Get("Authorization") != "Bearer fixture-token" || r.Header.Get("Cookie") != "" {
					t.Fatal("wrong endpoint, credential, or unexpected browser cookie")
				}
				if test.provider == ProviderCodex && r.Header.Get("ChatGPT-Account-ID") != "workspace" {
					t.Fatal("workspace header missing")
				}
				if test.provider == ProviderKimi {
					body, _ := io.ReadAll(r.Body)
					if r.Method != http.MethodPost || string(body) != "{}" {
						t.Fatal("membership request changed")
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(test.body))}, nil
			})}
			info, err := FetchSubscriptionMetadata(context.Background(), client, Account{Provider: test.provider, AuthMode: AuthModeOAuth, Token: "fixture-token", AccountID: "workspace"})
			if err != nil {
				t.Fatal(err)
			}
			if calls != 1 || info.Status != test.status || info.Currency != test.currency || info.ObservedAt.IsZero() {
				t.Fatalf("wrong metadata: %+v", info)
			}
			if test.renewal != "" && info.RenewsAt.Format("2006-01-02T15:04:05Z07:00") != test.renewal {
				t.Fatalf("wrong renewal: %+v", info)
			}
			if test.provider == ProviderClaude && (!info.RenewsAt.IsZero() || !info.ExpiresAt.IsZero() || info.StartsAt.IsZero()) {
				t.Fatal("creation was confused with renewal or expiry")
			}
		})
	}
}

func TestSubscriptionReaderRejectsWrongWorkspaceAndPrivateErrors(t *testing.T) {
	for _, test := range []struct {
		code int
		body string
	}{
		{200, `{"accounts":{"workspace":{"account":{"account_id":"other"},"subscription":{"renews_at":"2027-01-01"}}}}`},
		{403, `{"error":"fixture-private-token"}`},
		{200, `{"accounts":{"workspace":{"account":{"account_id":"workspace"},"subscription":{"renews_at":"fixture-private-token"}}}}`},
		{302, ""},
	} {
		client := &http.Client{Transport: subscriptionTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: test.code, Header: http.Header{"Location": {"https://invalid.example/"}}, Body: io.NopCloser(strings.NewReader(test.body))}, nil
		})}
		_, err := FetchSubscriptionMetadata(t.Context(), client, Account{Provider: ProviderCodex, AuthMode: AuthModeOAuth, Token: "fixture-token", AccountID: "workspace"})
		if err == nil || strings.Contains(err.Error(), "fixture-private-token") || strings.Contains(err.Error(), "fixture-token") {
			t.Fatalf("missing or unsafe error: %v", err)
		}
	}
}
