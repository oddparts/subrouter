package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
	"oddparts.dev/subrouter/selectacct"
)

func TestEmptyAndAgedStatusSnapshotsNeverCollectProviderData(t *testing.T) {
	var calls atomic.Int32
	ref := cacheTestAccountRef(t, proxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		t.Error("snapshot contacted provider")
		return usageOKResponse(), nil
	}))
	loaded, err := ref.claudeStore.ListAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ref.accounts = loaded
	server := Server{AccountRef: ref}
	handler := server.Handler()
	for _, path := range []string{"/_subrouter/usage-status", "/_subrouter/usage-status?snapshot=1"} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest("GET", path, nil))
		var rows []AccountUsageStatus
		if err := json.Unmarshal(recorder.Body.Bytes(), &rows); err != nil {
			t.Fatal(err)
		}
		if recorder.Code != 200 || len(rows) == 0 || rows[0].UsageObservation == nil || rows[0].UsageObservation.State != accounts.ObservationUnknown {
			t.Fatalf("empty snapshot=%d %s", recorder.Code, recorder.Body.String())
		}
	}
	ref.usageStatusMu.Lock()
	ref.usageStatusCache = []AccountUsageStatus{{AccountStatus: AccountStatus{ID: "example", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}, UsageFetchedAt: time.Now().Add(-time.Hour)}}
	ref.usageStatusAt = time.Now().Add(-time.Hour)
	ref.usageStatusMu.Unlock()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest("GET", "/_subrouter/usage-status?snapshot=1", nil))
	if calls.Load() != 0 {
		t.Fatalf("provider requests=%d", calls.Load())
	}
}

func TestServingHoldRemainsVisibleWithHealthyKimiQuota(t *testing.T) {
	gate := newAdmissionControl()
	key := admissionKeyFor(accounts.ProviderKimi, "kimi-user", "kimi-for-coding")
	gate.observe(key, http.StatusTooManyRequests, http.Header{"Retry-After": []string{"3600"}}, time.Now())
	server := Server{admission: gate}
	rows := server.withObservationMetadata([]AccountUsageStatus{{AccountStatus: AccountStatus{ID: "kimi-user", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth}, Active: true, Windows: []accounts.UsageWindow{{Name: "monthly", UsedPercent: 0}}}})
	if len(rows[0].ServingHolds) != 1 || rows[0].ServingHolds[0].Reason != "request_cooldown" || rows[0].Windows[0].UsedPercent != 0 {
		t.Fatalf("hold lost or provider quota invented: %+v", rows[0])
	}
}

func TestUsageCooldownDoesNotCreateServingHold(t *testing.T) {
	account := accounts.Account{ID: "claude", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fixture"}
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{account}, nil)
	ref.usageWindowsFailures = map[string]usageWindowsFailure{account.ID + "\x00claude": {at: time.Now(), retryAt: time.Now().Add(time.Minute)}}
	rows := (Server{AccountRef: ref}).withObservationMetadata([]AccountUsageStatus{{AccountStatus: AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode}, UsageFetchedAt: time.Now().Add(-time.Minute)}})
	if rows[0].UsageObservation.State != accounts.ObservationCooldown || len(rows[0].ServingHolds) != 0 {
		t.Fatalf("telemetry changed serving: %+v", rows[0])
	}
}

func TestReadUsageSnapshotUsesCredentialFencesWithoutCreatingPolicy(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	stored, _, err := store.AddAPIKeyForProvider("fixture", "sk-fixture-key", accounts.ProviderCodex)
	if err != nil {
		t.Fatal(err)
	}
	account, ok := stored.Account(stored.SourcePath(store))
	if !ok {
		t.Fatal("fixture account missing")
	}
	ref := &AccountRef{store: store, accounts: []accounts.Account{account}}
	ref.persistUsageStatusSnapshot([]AccountUsageStatus{{AccountStatus: AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode}, UsageFetchedAt: time.Now(), Windows: []accounts.UsageWindow{{Name: "weekly", UsedPercent: 22}}}})
	claudeStore := agentclaude.Store{Dir: t.TempDir()}
	rows, err := ReadUsageSnapshot(t.Context(), store, claudeStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || len(rows[0].Windows) != 1 {
		t.Fatalf("matching snapshot lost: %+v", rows)
	}
	if _, _, err := store.AddAPIKeyForProvider("fixture", "sk-replacement-key", accounts.ProviderCodex); err != nil {
		t.Fatal(err)
	}
	rows, err = ReadUsageSnapshot(t.Context(), store, claudeStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || len(rows[0].Windows) != 0 || rows[0].UsageObservation.State != accounts.ObservationUnknown {
		t.Fatalf("replaced key resurrected old quota: %+v", rows)
	}
	if _, err := os.Stat(filepath.Join(store.StoreDir(), "account-policy.json")); !os.IsNotExist(err) {
		t.Fatalf("display created policy state: %v", err)
	}
}

func TestKimiServingHoldKeepsMeasuredMonthlyQuota(t *testing.T) {
	observed := time.Now().Add(-time.Minute).UTC()
	holdUntil := time.Now().Add(time.Hour).UTC()
	a := accounts.Account{ID: "kimi-user", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth}
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{a}, nil)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	ref.usageStatusCache = []AccountUsageStatus{{
		AccountStatus:  AccountStatus{ID: a.ID, Provider: a.Provider, AuthMode: a.AuthMode},
		UsageFetchedAt: observed, Windows: []accounts.UsageWindow{{Name: "monthly", UsedPercent: 12}},
	}}
	scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	scheduler.MarkExhaustedUntil(a.Provider, a.ID, "", holdUntil)
	handler := (Server{AccountRef: ref, SchedulerRef: scheduler}).Handler()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status", nil))
	var rows []AccountUsageStatus
	if response.Code != http.StatusOK {
		t.Fatalf("usage status = %d", response.Code)
	}
	if err := json.Unmarshal(response.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || len(rows[0].Windows) != 1 || rows[0].Windows[0].Name != "monthly" || rows[0].Windows[0].UsedPercent != 12 {
		t.Fatalf("usage status = %+v, want the measured monthly quota", rows)
	}
	row := rows[0]
	if len(row.ServingHolds) != 1 || !row.ServingHolds[0].Until.Equal(holdUntil) || row.UsageObservation == nil || !row.UsageObservation.ObservedAt.Equal(observed) {
		t.Fatalf("observation = %+v, serving holds = %+v", row.UsageObservation, row.ServingHolds)
	}
}
