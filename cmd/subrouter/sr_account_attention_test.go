package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestAccountAttentionKeepsObservedCausesAndActionsTogether(t *testing.T) {
	now := time.Now().UTC()
	base := srUsageRow{email: "claude-very-long-account-name@example.test", provider: accounts.ProviderClaude, authMode: accounts.AuthModeOAuth}
	for _, test := range []struct {
		name, code, state, jsonState, message string
		mutate                                func(*srUsageRow)
	}{
		{name: "healthy", jsonState: "ready", mutate: func(*srUsageRow) {}},
		{name: "server still available despite client end date", jsonState: "ready", mutate: func(row *srUsageRow) { row.endsAt = now.Add(-time.Hour) }},
		{name: "configured expiry", code: "subscription_expired", state: "expired", jsonState: "expired", message: "update this account's configured end date on Subrouter", mutate: func(row *srUsageRow) { row.endsAt = now.Add(-time.Hour); row.ended = true }},
		{name: "revoked with pause", code: "credential_revoked", state: "revoked", jsonState: "error", message: "Check subscription renewal or reauthorize this account on Subrouter", mutate: func(row *srUsageRow) {
			row.revokedSince = now.Add(-time.Minute)
			row.servingHolds = []accounts.ServingHold{{Scope: "account", Reason: "request_hold", Until: now.Add(time.Hour)}}
		}},
		{name: "revoked with unknown quota", code: "credential_revoked", state: "revoked", jsonState: "error", message: "Upstream credential revoked", mutate: func(row *srUsageRow) {
			row.revokedSince = now.Add(-time.Minute)
			row.usageObservation = &accounts.ObservationMeta{State: accounts.ObservationUnknown}
		}},
		{name: "organization policy", code: "organization_oauth_disabled", state: "org disabled", jsonState: "error", message: "organization's access policy", mutate: func(row *srUsageRow) {
			row.revokedSince = now.Add(-time.Minute)
			row.revokedKind = "org_oauth_disallowed"
			row.servingHolds = []accounts.ServingHold{{Scope: "account", Until: now.Add(time.Hour)}}
		}},
		{name: "expired and revoked", code: "subscription_expired", state: "expired", jsonState: "expired", message: "Configured subscription access has expired", mutate: func(row *srUsageRow) {
			row.ended = true
			row.revokedSince = now.Add(-time.Minute)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			row := base
			test.mutate(&row)
			code, message := usageAccountAttention(row)
			if code != test.code || !strings.Contains(message, test.message) {
				t.Fatalf("attention=(%q, %q), want code=%q message containing %q", code, message, test.code, test.message)
			}
			if test.code == "credential_revoked" && strings.Contains(message, "has expired") {
				t.Fatal("revocation invented subscription expiry")
			}
			if test.code == "organization_oauth_disabled" && strings.Contains(message, "reauthorize") {
				t.Fatal("reauthorization cannot promise to repair organization policy")
			}
			if test.state != "" && usageGridState(row) != test.state {
				t.Fatalf("state=%q want=%q", usageGridState(row), test.state)
			}
			machine := srStatusAccountFromRow(row, now)
			if machine.ActionCode != code || machine.ActionMessage != message || machine.State != test.jsonState {
				t.Fatalf("JSON action differs from terminal: %+v", machine)
			}
			body, err := json.Marshal(machine)
			if err != nil {
				t.Fatal(err)
			}
			if test.code == "" && bytes.Contains(body, []byte("action_")) {
				t.Fatalf("healthy account acquired an attention hint: %s", body)
			}
		})
	}
}

func TestSnapshotAccountAttentionUsesFullNamesWithoutCollection(t *testing.T) {
	t.Setenv("COLUMNS", "72")
	t.Setenv("HOME", t.TempDir())
	now := time.Now().UTC()
	name := "claude-account-with-a-name-longer-than-the-table-column@example.test"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.URL.Path != "/_subrouter/usage-status" || req.URL.Query().Get("snapshot") != "1" || req.URL.Query().Has("refresh") {
			t.Errorf("status tried to collect: %s", req.URL)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if err := json.NewEncoder(w).Encode([]remoteServerUsageStatus{{ID: name, Email: name, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, RevokedSince: now.Add(-time.Minute), ServingHolds: []accounts.ServingHold{{Scope: "account", Until: now.Add(time.Hour)}}}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runner := srRunner{client: server.Client()}
	wire, available, err := runner.fetchServerUsageStatuses(context.Background(), srServerConfig{URL: server.URL})
	if err != nil || !available {
		t.Fatalf("snapshot: available=%t err=%v", available, err)
	}
	rows := usageRowsFromServerUsageStatuses(wire)
	var terminal, machine bytes.Buffer
	displayUsageRowsGrid(&terminal, rows, false, false, false)
	if err := writeSRStatusJSON(&machine, rows, "fixture", now); err != nil {
		t.Fatal(err)
	}
	wantFooter := fmt.Sprintf("%s [claude] Upstream credential revoked. Check subscription renewal or reauthorize this account on Subrouter.", name)
	if !strings.Contains(terminal.String(), wantFooter) {
		t.Fatalf("narrow status lost full account/action: %s", terminal.String())
	}
	if !strings.Contains(machine.String(), `"action_code": "credential_revoked"`) || !strings.Contains(machine.String(), `"state": "error"`) {
		t.Fatalf("JSON lost account attention: %s", machine.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("rendering issued %d requests, want one snapshot read and no collection", calls.Load())
	}
}
