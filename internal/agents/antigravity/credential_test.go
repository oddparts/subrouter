package antigravity

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var reference = time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)

// The CLI self-updates in the background and has persisted two different
// expiry encodings: the Go client writes golang.org/x/oauth2.Token, whose
// expiry is RFC 3339 under "expiry"; the earlier Node client wrote
// "expiry_date" as epoch milliseconds. Both must read correctly, because
// misreading an expiry either burns a refresh on every request or hands an
// upstream a dead token.
func TestParseCredentialAcceptsBothExpiryEncodings(t *testing.T) {
	want := time.Date(2026, 8, 19, 13, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		body string
	}{
		{
			name: "oauth2.Token RFC 3339 expiry",
			body: `{"access_token":"at","refresh_token":"rt","token_type":"Bearer","expiry":"2026-08-19T13:00:00Z"}`,
		},
		{
			name: "node epoch-millisecond expiry_date",
			body: `{"access_token":"at","refresh_token":"rt","token_type":"Bearer","expiry_date":1787144400000}`,
		},
		{
			name: "epoch milliseconds as a string",
			body: `{"access_token":"at","refresh_token":"rt","token_type":"Bearer","expiry_date":"1787144400000"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			credential, err := ParseCredential([]byte(tc.body), "test", reference)
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			if !credential.ExpiresAt.Equal(want) {
				t.Fatalf("ExpiresAt = %s, want %s", credential.ExpiresAt, want)
			}
			if credential.AccessToken != "at" || credential.RefreshToken != "rt" {
				t.Fatalf("tokens did not round-trip: %+v", credential)
			}
		})
	}
}

// expires_in is relative, so it only means anything against a clock.
func TestParseCredentialTreatsPersistedRelativeExpiryAsUnknown(t *testing.T) {
	credential, err := ParseCredential([]byte(`{"access_token":"at","refresh_token":"rt","expires_in":3600}`), "test", reference)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if !credential.ExpiresAt.IsZero() || !credential.NeedsRefresh(reference) {
		t.Fatalf("persisted relative expiry = %s, want unknown/refresh-required", credential.ExpiresAt)
	}
}

// An unparseable expiry must fail loudly. Falling back to a zero value would
// silently mark every credential expired and refresh on every single request.
func TestParseCredentialRejectsAnUnreadableExpiry(t *testing.T) {
	_, err := ParseCredential([]byte(`{"access_token":"at","refresh_token":"rt","expiry":"tomorrow"}`), "test", reference)
	if err == nil {
		t.Fatal("a non-RFC-3339 expiry must be an error, not a silent zero")
	}
	if !strings.Contains(err.Error(), unreadableCredentialPhrase) {
		t.Fatalf("error %q should carry the unreadable-credential phrase so the proxy classifies it terminal", err)
	}
}

func TestParseCredentialRejectsABlobWithNoTokens(t *testing.T) {
	if _, err := ParseCredential([]byte(`{"token_type":"Bearer"}`), "test", reference); err == nil {
		t.Fatal("a credential with neither token must be rejected")
	}
}

// The decode error must name its source and shape, and must not echo the blob.
func TestParseCredentialReportsShapeWithoutLeaking(t *testing.T) {
	body := []byte(`{"access_token":"ya29.secret-value","refresh_token":"1//secret-refresh"}` + "bplist00")
	_, err := ParseCredential(body, "antigravity keychain", reference)
	if err == nil {
		t.Fatal("trailing bytes must not decode")
	}
	message := err.Error()
	for _, want := range []string{unreadableCredentialPhrase, "from antigravity keychain", "trailing_kind=binary-plist"} {
		if !strings.Contains(message, want) {
			t.Fatalf("error %q is missing %q", message, want)
		}
	}
	for _, secret := range []string{"ya29.secret-value", "1//secret-refresh"} {
		if strings.Contains(message, secret) {
			t.Fatalf("error leaked a secret: %q", message)
		}
	}
}

func TestNeedsRefreshUsesTheSameLeadAsTheCLI(t *testing.T) {
	live := CredentialInfo{AccessToken: "at", ExpiresAt: reference.Add(30 * time.Minute)}
	if live.NeedsRefresh(reference) {
		t.Fatal("a token with 30 minutes left does not need a refresh")
	}
	soon := CredentialInfo{AccessToken: "at", ExpiresAt: reference.Add(4 * time.Minute)}
	if !soon.NeedsRefresh(reference) {
		t.Fatal("a token inside the five-minute lead must be refreshed before use")
	}
	unknown := CredentialInfo{AccessToken: "at"}
	if !unknown.NeedsRefresh(reference) {
		t.Fatal("a credential with no stated expiry must be refreshed rather than trusted")
	}
	empty := CredentialInfo{ExpiresAt: reference.Add(time.Hour)}
	if !empty.NeedsRefresh(reference) {
		t.Fatal("a credential with no access token always needs a refresh")
	}
}

// The current CLI wraps the JSON payload in the keychain as
// "go-keyring-base64:" plus base64, and nests the oauth2.Token under "token"
// next to an "auth_method" marker. Both the wrapped-nested shape and the older
// flat shape must read, because the CLI self-updates in the background.
func TestParseCredentialUnwrapsTheKeyringEnvelope(t *testing.T) {
	inner := `{"access_token":"at","refresh_token":"rt","token_type":"Bearer","expiry":"2026-08-19T13:00:00Z"}`
	envelope := `{"token":` + inner + `,"auth_method":"oauth"}`
	wrapped := "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(envelope))
	credential, err := ParseCredential([]byte(wrapped), "antigravity keychain", reference)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if credential.AccessToken != "at" || credential.RefreshToken != "rt" {
		t.Fatalf("tokens did not round-trip: %+v", credential)
	}
	if want := time.Date(2026, 8, 19, 13, 0, 0, 0, time.UTC); !credential.ExpiresAt.Equal(want) {
		t.Fatalf("ExpiresAt = %s, want %s", credential.ExpiresAt, want)
	}
}

func stubOAuthClient(t *testing.T, client oauthClient) {
	t.Helper()
	t.Setenv("SUBROUTER_ANTIGRAVITY_CLIENT_ID", client.id)
	t.Setenv("SUBROUTER_ANTIGRAVITY_CLIENT_SECRET", client.secret)
}

func stubTokenURL(t *testing.T, server *httptest.Server) {
	t.Helper()
	restore := oauthTokenURL
	oauthTokenURL = server.URL
	t.Cleanup(func() { oauthTokenURL = restore })
}

func TestRefreshCredentialExchangesTheRefreshToken(t *testing.T) {
	var gotForm string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm failed: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotForm = r.Form.Encode()
		if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Errorf("Content-Type = %q, want form encoding", r.Header.Get("Content-Type"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "fresh-access",
			"expires_in":   3599,
			"token_type":   "Bearer",
			"id_token":     "fresh-id",
		})
	}))
	defer server.Close()
	stubTokenURL(t, server)
	stubOAuthClient(t, oauthClient{id: "test-client-id", secret: "test-client-secret"})

	refreshed, err := RefreshCredential(context.Background(), server.Client(),
		CredentialInfo{AccessToken: "stale", RefreshToken: "rt", IDToken: "old-id"}, reference)
	if err != nil {
		t.Fatalf("refresh failed: %v", err)
	}
	if refreshed.AccessToken != "fresh-access" {
		t.Fatalf("AccessToken = %q, want the refreshed value", refreshed.AccessToken)
	}
	// Google does not rotate the refresh token on every exchange, so an absent
	// one in the response must not blank the stored value.
	if refreshed.RefreshToken != "rt" {
		t.Fatalf("RefreshToken = %q, want the existing token preserved", refreshed.RefreshToken)
	}
	if refreshed.IDToken != "fresh-id" {
		t.Fatalf("IDToken = %q, want the refreshed value", refreshed.IDToken)
	}
	if want := reference.Add(3599 * time.Second); !refreshed.ExpiresAt.Equal(want) {
		t.Fatalf("ExpiresAt = %s, want %s", refreshed.ExpiresAt, want)
	}
	for _, want := range []string{"grant_type=refresh_token", "refresh_token=rt", "client_id="} {
		if !strings.Contains(gotForm, want) {
			t.Fatal("refresh request form is missing an expected field")
		}
	}
}

func TestRefreshCredentialDoesNotReplaySecretsAcrossRedirects(t *testing.T) {
	var sinkCalls int
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		sinkCalls++
	}))
	defer sink.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if err := request.ParseForm(); err != nil {
			t.Error("refresh request form could not be parsed")
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		if request.Form.Get("refresh_token") != "refresh-secret" || request.Form.Get("client_secret") != "client-secret" {
			t.Error("refresh request omitted an expected credential field")
			http.Error(w, "invalid credentials", http.StatusBadRequest)
			return
		}
		http.Redirect(w, request, sink.URL, http.StatusPermanentRedirect)
	}))
	defer redirector.Close()
	stubTokenURL(t, redirector)
	stubOAuthClient(t, oauthClient{id: "client-id", secret: "client-secret"})

	_, err := RefreshCredential(t.Context(), redirector.Client(), CredentialInfo{RefreshToken: "refresh-secret"}, reference)
	if err == nil || !strings.Contains(err.Error(), "308") {
		t.Fatalf("refresh error = %v, want rejected redirect", err)
	}
	if sinkCalls != 0 {
		t.Fatalf("redirect sink received %d credential-bearing requests", sinkCalls)
	}
}

// A rotated refresh token must replace the stored one, or the next refresh
// presents a token Google has already retired.
func TestRefreshCredentialAdoptsARotatedRefreshToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "fresh-access",
			"refresh_token": "rotated",
			"expires_in":    3600,
		})
	}))
	defer server.Close()
	stubTokenURL(t, server)
	stubOAuthClient(t, oauthClient{id: "test-client-id", secret: "test-client-secret"})

	refreshed, err := RefreshCredential(context.Background(), server.Client(),
		CredentialInfo{RefreshToken: "original"}, reference)
	if err != nil {
		t.Fatalf("refresh failed: %v", err)
	}
	if refreshed.RefreshToken != "rotated" {
		t.Fatalf("RefreshToken = %q, want the rotated token", refreshed.RefreshToken)
	}
}

// A revoked or reused grant comes back as invalid_grant, which the proxy
// already classifies as terminal.
func TestRefreshCredentialSurfacesInvalidGrant(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`))
	}))
	defer server.Close()
	stubTokenURL(t, server)
	stubOAuthClient(t, oauthClient{id: "test-client-id", secret: "test-client-secret"})

	_, err := RefreshCredential(context.Background(), server.Client(), CredentialInfo{RefreshToken: "dead"}, reference)
	if err == nil {
		t.Fatal("a 400 invalid_grant must be an error")
	}
	if !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("error %q must carry invalid_grant so the proxy marks the account for re-auth", err)
	}
}

func TestRefreshCredentialRejectsAMissingRefreshToken(t *testing.T) {
	if _, err := RefreshCredential(context.Background(), nil, CredentialInfo{AccessToken: "at"}, reference); err == nil {
		t.Fatal("a credential with no refresh token cannot be refreshed")
	}
}

// A 200 with no access token is a protocol violation, not a success.
func TestRefreshCredentialRejectsAnEmptyAccessToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"expires_in":3600}`))
	}))
	defer server.Close()
	stubTokenURL(t, server)
	stubOAuthClient(t, oauthClient{id: "test-client-id", secret: "test-client-secret"})

	if _, err := RefreshCredential(context.Background(), server.Client(), CredentialInfo{RefreshToken: "rt"}, reference); err == nil {
		t.Fatal("a 200 with no access token must be rejected")
	}
}

// The CLI binary carries more than one OAuth client and does not record which
// one a credential was issued to, so a rejection of the client — not of the
// credential — must advance to the next candidate.
func TestRefreshCredentialReportsWhenNoClientIsAvailable(t *testing.T) {
	stubOAuthClient(t, oauthClient{})
	_, err := RefreshCredential(context.Background(), nil, CredentialInfo{RefreshToken: "rt"}, reference)
	if err == nil {
		t.Fatal("refresh with no available OAuth client must fail")
	}
	if !strings.Contains(err.Error(), "no Antigravity OAuth client available") {
		t.Fatalf("error %q should name the missing client and the remedy", err)
	}
}

func TestOAuthClientFromEnvRequiresBothValues(t *testing.T) {
	t.Setenv("SUBROUTER_ANTIGRAVITY_CLIENT_ID", "env-id")
	t.Setenv("SUBROUTER_ANTIGRAVITY_CLIENT_SECRET", "env-secret")
	client, ok := oauthClientFromEnv()
	if !ok || client.id != "env-id" || client.secret != "env-secret" {
		t.Fatalf("got %+v, %v; want the configured pair", client, ok)
	}

	t.Setenv("SUBROUTER_ANTIGRAVITY_CLIENT_SECRET", "")
	if _, ok := oauthClientFromEnv(); ok {
		t.Fatal("a client id without a secret must not be used")
	}
}

func TestRefreshCredentialUsesTheImportedClientBinding(t *testing.T) {
	credential, err := ParseCredential([]byte(`{"token":{"refresh_token":"fixture"},"oauth_client_id":"bound","oauth_client_secret":"fixture"}`), "test", reference)
	if err != nil {
		t.Fatal(err)
	}
	stubOAuthClient(t, oauthClient{id: "configured", secret: "fixture"})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("client_id") != "bound" {
			t.Error("refresh did not use the imported OAuth client")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "fixture", "expires_in": 3600})
	}))
	defer server.Close()
	stubTokenURL(t, server)
	if _, err := RefreshCredential(t.Context(), server.Client(), credential, reference); err != nil {
		t.Fatal(err)
	}
}
