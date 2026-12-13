package proxy

import (
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
)

func TestV2AccountHistoryRetainsBucketsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(dir, "empty-codex"))
	a := accounts.Account{ID: "private-history", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture-access"}
	ref := &AccountRef{accounts: []accounts.Account{a}, store: accounts.CodexStore{Dir: filepath.Join(dir, "accounts")}, claudeStore: agentclaude.Store{Dir: dir}}
	now := time.Now().UTC()
	minute := now.Truncate(time.Minute)
	coarse := now.Add(-2 * 24 * time.Hour).Truncate(5 * time.Minute).Add(time.Minute)
	hourly := now.Add(-8 * 24 * time.Hour).Truncate(time.Hour).Add(time.Minute)
	type observation struct {
		at    time.Time
		value float64
	}
	observations := []observation{
		{hourly.Add(2 * time.Minute), 12},
		{hourly, 10},
		{coarse, 20},
		{coarse.Add(time.Minute), 21},
		{minute.Add(-time.Minute), 35},
		{minute.Add(-2 * time.Minute), 34},
		{now.Add(-31 * 24 * time.Hour), 99},
	}
	row := AccountUsageStatus{AccountStatus: AccountStatus{ID: a.ID, Provider: a.Provider}, UsageFresh: true, PlanType: "pro"}
	for _, reading := range observations {
		row.UsageFetchedAt = reading.at
		row.Windows = []accounts.UsageWindow{{Name: "weekly", UsedPercent: reading.value, ResetAt: now.Add(time.Hour)}}
		ref.recordPiUsage([]AccountUsageStatus{row})
		ref.persistUsageStatusSnapshot([]AccountUsageStatus{row})
	}
	fresh := a
	fresh.Token = "fixture-rotated"
	ref.replace(fresh)
	restarted := &AccountRef{accounts: []accounts.Account{fresh}, store: ref.store, claudeStore: ref.claudeStore}
	restarted.restoreUsageStatusSnapshot()
	h := Server{AccountRef: restarted, Sessions: newSessionStore(t)}.Handler()
	w := piRequest(h, "accounts", "")
	var list struct {
		Accounts []map[string]json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != http.StatusOK || len(list.Accounts) != 1 {
		t.Fatalf("GET accounts = %d %s", w.Code, w.Body.String())
	}
	var id string
	if err := json.Unmarshal(list.Accounts[0]["id"], &id); err != nil || !publicAccountPattern.MatchString(id) || list.Accounts[0]["windows"] != nil {
		t.Fatal("inventory must expose opaque account metadata")
	}
	w = piRequest(h, "accounts/"+id, "")
	var account map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &account); err != nil || w.Code != http.StatusOK || account["windows"] != nil ||
		string(account["id"]) != `"`+id+`"` {
		t.Fatalf("GET account = %d %s", w.Code, w.Body.String())
	}
	query := url.Values{"from": {hourly.Format(time.RFC3339Nano)}, "to": {minute.Add(-time.Minute).Format(time.RFC3339Nano)}}
	w = piRequest(h, "accounts/"+id+"/usage?"+query.Encode(), "")
	var usage piAccount
	if err := json.Unmarshal(w.Body.Bytes(), &usage); err != nil || w.Code != http.StatusOK || len(usage.Windows) != 1 {
		t.Fatalf("GET account usage = %d %s", w.Code, w.Body.String())
	}
	readings := usage.Windows[0].Readings
	if len(readings) != 3 || *readings[0].Used != 12 || *readings[1].Used != 21 || *readings[2].Used != 34 {
		t.Fatalf("unexpected 30-day buckets or inclusion of the exclusive end: %s", w.Body.String())
	}
	w = piRequest(h, "usage?snapshot=1", "")
	var current struct {
		Accounts []piAccount `json:"accounts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &current); err != nil || w.Code != http.StatusOK || len(current.Accounts) != 1 {
		t.Fatalf("GET current usage = %d %s", w.Code, w.Body.String())
	}
	for _, window := range current.Accounts[0].Windows {
		for _, reading := range window.Readings {
			if reading.At.Before(now.Add(-time.Hour)) {
				t.Fatalf("current usage included historical readings: %s", w.Body.String())
			}
		}
	}
	if w := piRequest(h, "accounts/00000000/usage", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown account usage status = %d", w.Code)
	}
	if w := piRequest(h, "accounts/"+id+"/usage?from=invalid", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid account usage range status = %d", w.Code)
	}
}

func TestV2HistoryWindowRetainsLastObservationAndReset(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	first := now.Add(-2 * 24 * time.Hour)
	second := first.Add(3 * time.Minute)
	priorReset, nextReset := first.Add(time.Minute), now.Add(time.Hour)
	data := []v2HistoryReading{
		{piReading: piReading{At: second, ResetAt: &nextReset}},
		{piReading: piReading{At: first, ResetAt: &priorReset}},
		{piReading: piReading{At: now.Add(-31 * 24 * time.Hour)}},
	}
	got := compactV2History(data, now)
	if len(got) != 1 || !got[0].At.Equal(second) || !got[0].ResetAt.Equal(nextReset) || !got[0].Discontinuous {
		t.Fatal("coarse bucket did not keep its latest observation and account for the reset")
	}
}

func TestV2HistoryConcurrentWritersAndReplacement(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	a := accounts.Account{ID: "history-account", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture-token"}
	now := time.Now().UTC().Truncate(time.Minute)
	history := v2HistoryFor(store, a)
	var wg sync.WaitGroup
	for i := 1; i <= 8; i++ {
		wg.Go(func() {
			row := AccountUsageStatus{AccountStatus: AccountStatus{ID: a.ID, Provider: a.Provider},
				UsageFresh: true, UsageFetchedAt: now.Add(-time.Duration(i) * time.Minute),
				Windows: []accounts.UsageWindow{{Name: "weekly", UsedPercent: float64(i)}},
			}
			if err := v2HistoryFor(store, a).observe(a, row, now); err != nil {
				t.Errorf("record fixture reading %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	got, err := history.read(a)
	if err != nil || len(got.Windows["weekly"].Readings) != 8 {
		t.Fatalf("concurrent history writes retained %d readings, error %v", len(got.Windows["weekly"].Readings), err)
	}
	replaced := a
	replaced.Token = "fixture-other-token"
	got, err = history.read(replaced)
	if err != nil || len(got.Windows) != 0 {
		t.Fatal("replacement credential could read a previous login's history")
	}
	ref := &AccountRef{store: store}
	ref.invalidateReplacedAccountUsage([]accounts.Account{a}, []accounts.Account{replaced})
	got, err = history.read(a)
	if err != nil || len(got.Windows) != 0 {
		t.Fatal("replacement did not retire the previous history")
	}
}
