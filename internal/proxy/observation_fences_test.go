package proxy

import (
	"path/filepath"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestObservationFailureStateSurvivesProjection(t *testing.T) {
	a := accounts.Account{ID: "fixture", Provider: accounts.ProviderKimi, Token: "fixture-token"}
	r := NewAccountRef(accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}, []accounts.Account{a}, nil)
	r.usageObservations = map[string]accounts.ObservationMeta{a.ID + "\x00" + string(a.Provider): {State: accounts.ObservationUnavailable, AttemptedAt: time.Now(), NextAttemptAt: time.Now().Add(time.Minute), Failure: &accounts.ObservationFailure{Kind: "provider_error"}}}
	got := r.usageObservation(a, time.Time{})
	if got.State != accounts.ObservationUnavailable {
		t.Fatalf("first failed observation projected as %q, want unavailable", got.State)
	}
}
func TestObservationOldWorkerCannotClearNewClaim(t *testing.T) {
	a := accounts.Account{ID: "fixture", Provider: accounts.ProviderClaude, Token: "old"}
	b := a
	b.Token = "replacement"
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	newer := NewAccountRef(store, []accounts.Account{b}, nil)
	if _, err := newer.claimUsageCollection(b); err != nil {
		t.Fatal(err)
	}
	older := NewAccountRef(store, []accounts.Account{a}, nil)
	older.invalidateReplacedAccountUsage([]accounts.Account{a}, []accounts.Account{b})
	if _, err := newer.claimUsageCollection(b); err == nil {
		t.Fatal("late old-worker reload cleared replacement claim and allowed duplicate provider collection")
	}
}
func TestObservationRemovedAccountCannotPublish(t *testing.T) {
	a := accounts.Account{ID: "fixture", Provider: accounts.ProviderKimi, Token: "old"}
	r := NewAccountRef(accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}, []accounts.Account{a}, nil)
	got, live := r.collectProviderUsage(t.Context(), a, func() (AccountUsageStatus, accounts.Account, error) {
		r.mu.Lock()
		r.accounts = nil
		r.mu.Unlock()
		return AccountUsageStatus{QuotaUsageKnown: true, Windows: []accounts.UsageWindow{{Name: "weekly", UsedPercent: 22}}}, a, nil
	})
	if live || got.QuotaUsageKnown || len(got.Windows) > 0 {
		t.Fatal("removed account late response remained fresh/publishable")
	}
}

func TestUsageCollectionReplacementCannotInheritOldMeasurement(t *testing.T) {
	account := accounts.Account{ID: "fixture", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "old"}
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	clock := time.Now()
	ref := NewAccountRef(store, []accounts.Account{account}, nil)
	ref.collectionNow = func() time.Time { return clock }
	if _, live := ref.collectProviderUsage(t.Context(), account, func() (AccountUsageStatus, accounts.Account, error) {
		return AccountUsageStatus{Windows: []accounts.UsageWindow{{Name: "monthly", UsedPercent: 90}}}, account, nil
	}); !live {
		t.Fatal("fixture did not collect the old credential's measurement")
	}
	replacement := account
	replacement.Token = "replacement"
	other := NewAccountRef(store, []accounts.Account{replacement}, nil)
	other.collectionNow = func() time.Time { return clock }
	row, live := other.collectProviderUsage(t.Context(), replacement, func() (AccountUsageStatus, accounts.Account, error) {
		t.Fatal("replacement bypassed shared cadence")
		return AccountUsageStatus{}, replacement, nil
	})
	if live || row.UsageObservation == nil || !row.UsageObservation.ObservedAt.IsZero() || len(row.Windows) != 0 {
		t.Fatalf("replacement inherited the old measurement: %+v", row)
	}
}
