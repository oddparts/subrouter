package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

func TestV2DiagnosticsSafeReadOnlyProjections(t *testing.T) {
	accountsFixture := []accounts.Account{
		{ID: "internal-codex-account", Label: "private label", Email: "private@example.test", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture-access"},
		{ID: "internal-claude-account", Label: "private Claude label", Email: "claude-private@example.test", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fixture-claude-access"},
	}
	ids := newV2Identities("")
	publicID, err := ids.id(accountsFixture[0])
	if err != nil {
		t.Fatal("create fixture public identity")
	}
	claudePublicID, err := ids.id(accountsFixture[1])
	if err != nil {
		t.Fatal("create Claude fixture public identity")
	}
	server := Server{Accounts: accountsFixture, v2IDs: ids, ErrorEvents: NewErrorEventLog("", nil), Traffic: NewTrafficStats(time.Now())}
	server.ErrorEvents.record(ErrorEvent{
		At: time.Now().UTC(), Provider: accounts.ProviderCodex, Account: accountsFixture[0].ID,
		Status: http.StatusBadGateway, ErrorClass: "upstream_5xx", ErrorType: "private-provider-error",
		Message: "private provider response detail", RequestID: "safe-request-id",
	}, func() AccountPoolSnapshot {
		return AccountPoolSnapshot{
			Provider: accounts.ProviderCodex, Total: 1,
			Accounts: []AccountState{{Account: accountsFixture[0].ID, Tier: "plan", Known: true, Headroom: 0.5}},
		}
	})
	server.claudeCosts = newClaudeCostStore("")
	server.claudeCosts.markDead(accountsFixture[1].ID, accountsFixture[1].CredentialIdentity(), claudeRevokedState{
		Kind: "revoked", Status: http.StatusUnauthorized, ErrorType: "private-provider-error",
		ErrorMessage: "private credential error", RequestID: "safe-credential-request", Source: "proxy",
	})
	server.codexCapacity = newCodexCapacityStats()
	server.codexCapacity.noteFailure(accountsFixture[0].ID, "private-session", "private-provider-error", time.Minute, 1)
	server.codexCapacityEvents = newCodexCapacityEventLog("")
	server.codexCapacityEvents.record(CodexCapacityEvent{
		Time: time.Now().UTC(), Transport: "http", Account: accountsFixture[0].ID,
		Model: "gpt-fixture", Agent: "private-agent", Session: "private-session",
		Reason: "private-provider-error", Outcome: codexCapacityOutcomeClientVisible,
	})
	server.SchedulerRef = selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	server.SchedulerRef.NotePlacement(accounts.ProviderCodex, accountsFixture[0].ID, "gpt-fixture")
	server.StreamDrops = &StreamDropStats{}
	server.StreamDrops.Observe("proxy", time.Now())
	server.Traffic.observe(http.StatusBadGateway, true)
	server.Traffic.observeClientVersion("private-session")

	from := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	to := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	for _, endpoint := range []string{
		"errors", "account-state", "credential-failures", "capacity", "placements",
		"traffic", "streams", "metrics", "transcript-stats",
	} {
		t.Run(endpoint, func(t *testing.T) {
			path := v2Base + "/diagnostics/" + endpoint
			if endpoint == "errors" || endpoint == "credential-failures" {
				path += "?from=" + from + "&to=" + to + "&limit=50"
			}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, path, nil)
			server.v2Diagnostics(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", recorder.Code)
			}
			body := recorder.Body.String()
			for _, forbidden := range []string{
				accountsFixture[0].ID, accountsFixture[1].ID,
				accountsFixture[0].Email, accountsFixture[1].Email,
				"private label", "private Claude label", "private provider response detail",
				"private credential error", "private-provider-error", "private-session", "private-agent",
			} {
				if strings.Contains(body, forbidden) {
					t.Fatal("diagnostics exposed private account or provider detail")
				}
			}
			if endpoint == "credential-failures" {
				if !strings.Contains(body, claudePublicID) {
					t.Fatal("credential diagnostics omitted the stable opaque account ID")
				}
			} else if endpoint == "errors" || endpoint == "account-state" || endpoint == "capacity" || endpoint == "placements" || endpoint == "metrics" {
				if !strings.Contains(body, publicID) {
					t.Fatal("diagnostics omitted the stable opaque account ID")
				}
			}
		})
	}
}

func TestV2DiagnosticsRejectsInvalidRangeAndUnknownPaths(t *testing.T) {
	from, to := time.Unix(10, 0), time.Unix(20, 0)
	if !v2DiagnosticWithin(from, from, to) || v2DiagnosticWithin(to, from, to) {
		t.Fatal("diagnostic time range is not half-open")
	}
	server := Server{v2IDs: newV2Identities("")}
	for _, requestPath := range []string{
		v2Base + "/diagnostics/errors?from=bad",
		v2Base + "/diagnostics/not-a-route",
	} {
		recorder := httptest.NewRecorder()
		server.v2Diagnostics(recorder, httptest.NewRequest(http.MethodGet, requestPath, nil))
		if recorder.Code < 400 {
			t.Fatalf("path %q returned HTTP %d, want an error", requestPath, recorder.Code)
		}
	}
}
