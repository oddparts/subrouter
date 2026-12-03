package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	baseaccount "oddparts.dev/subrouter/account"
	"oddparts.dev/subrouter/internal/accounts"
)

func TestNativeStatusDefaultsToSnapshotAndRefreshIsExplicit(t *testing.T) {
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	}))
	defer server.Close()
	runner := srRunner{client: server.Client()}
	config := srServerConfig{Name: "fixture", URL: server.URL}
	if _, _, err := runner.fetchServerUsageStatuses(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runner.fetchServerUsageStatuses(withSRObservationRefresh(context.Background(), true), config); err != nil {
		t.Fatal(err)
	}
	if len(queries) != 2 || queries[0] != "snapshot=1" || queries[1] != "refresh=1" {
		t.Fatalf("queries=%v", queries)
	}
}

func TestReportingCooldownDoesNotDescribeServingAsThrottled(t *testing.T) {
	row := srUsageRow{provider: accounts.ProviderClaude, authMode: accounts.AuthModeOAuth, active: true, usageThrottled: true, usageObservation: &accounts.ObservationMeta{State: accounts.ObservationCooldown, ObservedAt: time.Now().Add(-time.Minute), NextAttemptAt: time.Now().Add(time.Minute)}}
	if state := usageGridState(row); strings.Contains(state, "throttled") || strings.Contains(state, "error") {
		t.Fatalf("state=%q", state)
	}
	if data := usageGridObservationCell(row).Text; !strings.Contains(data, "usage data cooldown") {
		t.Fatalf("reporting=%q", data)
	}
	row.provider = accounts.ProviderKimi
	row.servingHolds = []accounts.ServingHold{{Reason: "request_rate_limit", Scope: "model", Model: "kimi-for-coding", Until: time.Now().Add(time.Hour)}}
	if state := usageGridState(row); state != "model hold" {
		t.Fatalf("healthy quota hid serving hold: %q", state)
	}
	if state := srStatusAccountState(row); state != "model_hold" {
		t.Fatalf("JSON state=%q", state)
	}
}

func TestLocalStatusRefreshUsesSharedCollectionBudget(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("SUBROUTER_STATE_DIR", filepath.Join(root, "state"))
	fetches := 0
	runner := srRunner{
		store: accounts.CodexStore{Dir: filepath.Join(root, "accounts")},
		kimi: fakeKimiUsageStore{
			accounts: []baseaccount.Account{{ID: "kimi-subscription:fixture", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "fixture"}},
			plan:     "subscription", windows: []accounts.UsageWindow{{Name: "weekly", UsedPercent: 20}}, fetches: &fetches,
		},
	}
	if _, err := runner.fetchUsageRows(t.Context()); err != nil {
		t.Fatal(err)
	}
	if fetches != 0 {
		t.Fatalf("ordinary status collected provider usage %d times", fetches)
	}
	ctx := withSRObservationRefresh(t.Context(), true)
	for range 2 {
		rows, err := runner.fetchUsageRows(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || len(rows[0].windows) != 1 {
			t.Fatalf("explicit refresh lost shared observation: %+v", rows)
		}
	}
	if fetches != 1 {
		t.Fatalf("two independent local refresh controllers made %d provider calls, want one budgeted attempt", fetches)
	}
}
