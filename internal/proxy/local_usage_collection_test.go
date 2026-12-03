package proxy

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestUnknownLocalAPIKeyDoesNotConsumeProviderBudget(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(map[bool]string{false: "unobserved", true: "daemon observation"}[cached], func(t *testing.T) {
			store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
			stored := accounts.StoredCodexAccount{Email: "fixture", Provider: accounts.ProviderOpenRouter, Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "fixture"}}
			account, ok := stored.Account(stored.SourcePath(store))
			if !ok {
				t.Fatal("missing fixture account")
			}
			now := time.Now().UTC().Truncate(time.Second)
			calls := 0
			ref := NewAccountRef(store, []accounts.Account{account}, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, errors.New("unexpected provider request")
			})})
			ref.collectionNow = func() time.Time { return now }
			path := usageCollectionPath(store, account)
			var before []byte
			if cached {
				meta := accounts.ObservationMeta{State: accounts.ObservationFresh, Source: "openrouter_usage", AttemptedAt: now.Add(-time.Minute), ObservedAt: now.Add(-time.Minute), NextAttemptAt: now.Add(time.Minute), RetrySource: "cadence"}
				if err := withUsageCollectionRecord(path, func(record *usageCollectionRecord) error {
					record.CredentialKey = usageWindowsCredentialKey(account)
					record.Meta = meta
					record.Status = &AccountUsageStatus{AccountStatus: AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode, AuthChecked: true, AuthValid: true}, ProviderHealth: "auth ok", QuotaUsageKnown: true, Windows: []accounts.UsageWindow{{Name: "daily", UsedPercent: 25}}, UsageFetchedAt: meta.ObservedAt, UsageObservation: &meta}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				var err error
				before, err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx := context.WithValue(t.Context(), unknownAPIKeyUpstreamsKey{}, true)
			got := ref.keyedAPIUsageStatus(ctx, stored, AccountUsageStatus{AccountStatus: AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode}})
			if calls != 0 || got.UsageFresh || got.UsageObservation == nil || got.UsageObservation.State == accounts.ObservationFresh {
				t.Fatalf("uncollected local status claimed a fresh provider read: calls=%d status=%+v", calls, got)
			}
			if cached {
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatalf("local display changed daemon collection record: err=%v", err)
				}
				if len(got.Windows) != 1 || got.Windows[0].UsedPercent != 25 || got.ProviderHealth != "auth ok" || !got.UsageFetchedAt.Equal(now.Add(-time.Minute)) || !got.UsageObservation.NextAttemptAt.Equal(now.Add(time.Minute)) {
					t.Fatalf("local display lost daemon observation: %+v", got)
				}
				if _, err := ref.claimUsageCollection(account); err == nil {
					t.Fatal("local display cleared the daemon's current deadline")
				}
				now = now.Add(time.Minute)
			} else {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unobserved local display created a collection record: %v", err)
				}
				if got.ProviderHealth != "not checked" || got.UsageObservation.State != accounts.ObservationUnknown {
					t.Fatalf("unobserved provider was presented as measured: %+v", got)
				}
			}
			if _, err := ref.claimUsageCollection(account); err != nil {
				t.Fatalf("local display postponed the next authorized provider attempt: %v", err)
			}
		})
	}
}
