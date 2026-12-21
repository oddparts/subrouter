package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

const subscriptionFixture = `{"accounts":{"workspace":{"account":{"account_id":"workspace"},"subscription":{"has_active_subscription":true,"renews_at":"2027-01-20T06:17:06Z","billing_period":"monthly","billing_currency":"CAD"},"last_active_subscription":{"will_renew":true}}}}`

func TestSubscriptionCollectionStartsOnServerWithoutClientRefresh(t *testing.T) {
	account := accounts.Account{ID: "fixture", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture-token", AccountID: "workspace"}
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/backend-api/accounts/check/v5" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected provider request")
		}
		calls.Add(1)
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(subscriptionFixture))}, nil
	})}
	ref := NewAccountRef(accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}, []accounts.Account{account}, client)
	ref.usageStatusCache = []AccountUsageStatus{{AccountStatus: AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode, Error: "quota telemetry unavailable"}}}
	server := Server{AccountRef: ref}
	multi := &MultiTenant{Base: server}
	handler := multi.Handler(server.Handler())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); multi.RunSubscriptionMetadataRefresher(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(2 * time.Second)
	for {
		rows := ref.withSubscriptionMetadata([]AccountUsageStatus{{AccountStatus: AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode}}})
		if rows[0].Subscription != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not collect billing metadata without a client refresh")
		}
		time.Sleep(5 * time.Millisecond)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/_subrouter/usage-status?snapshot=1", nil))
	var rows []AccountUsageStatus
	if err := json.Unmarshal(response.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Subscription == nil || rows[0].Subscription.Currency != "CAD" || rows[0].Error != "quota telemetry unavailable" {
		t.Fatalf("metadata or quota state lost: %s", response.Body.String())
	}
	ref.refreshSubscriptionMetadata(t.Context())
	if calls.Load() != 1 || len(ref.usageObservations) != 0 {
		t.Fatal("billing bypassed cadence or modified quota observations")
	}
}

func TestSubscriptionCachePreservesRetryAfterAndFencesOwnership(t *testing.T) {
	account := accounts.Account{ID: "fixture", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture-token", AccountID: "workspace"}
	now := time.Now().UTC().Truncate(time.Second)
	clock := now
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls > 1 {
			return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {clock.Add(2 * time.Hour).Format(http.TimeFormat)}}, Body: io.NopCloser(strings.NewReader("private-error"))}, nil
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(subscriptionFixture))}, nil
	})}
	ref := NewAccountRef(accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}, []accounts.Account{account}, client)
	ref.collectionNow = func() time.Time { return clock }
	status := []AccountUsageStatus{{AccountStatus: AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode}}}
	ref.refreshSubscriptionMetadata(t.Context())
	first := ref.withSubscriptionMetadata(status)[0]
	if first.Subscription == nil || !first.Subscription.ObservedAt.Equal(now) {
		t.Fatal("initial metadata was not saved")
	}
	clock = now.Add(10 * time.Minute)
	account.Token = "rotated-fixture-token"
	ref.replace(account)
	if ref.withSubscriptionMetadata(status)[0].Subscription == nil {
		t.Fatal("same-workspace token rotation discarded metadata")
	}
	ref.refreshSubscriptionMetadata(t.Context())
	if calls != 1 {
		t.Fatal("token rotation bypassed the metadata cadence")
	}
	clock = now.Add(2 * time.Hour)
	ref.refreshSubscriptionMetadata(t.Context())
	last := ref.withSubscriptionMetadata(status)[0]
	if last.Subscription == nil || !last.Subscription.ObservedAt.Equal(now) || last.SubscriptionObservation == nil || last.SubscriptionObservation.State != accounts.ObservationCooldown {
		t.Fatal("failure replaced last-good metadata or its observation time")
	}
	clock = clock.Add(time.Minute)
	ref.refreshSubscriptionMetadata(t.Context())
	if calls != 2 {
		t.Fatal("provider Retry-After was bypassed")
	}
	clock = now.Add(25 * time.Hour)
	expired := ref.withSubscriptionMetadata(status)[0]
	if expired.Subscription != nil || expired.SubscriptionObservation.State == accounts.ObservationFresh {
		t.Fatal("expired metadata survived a snapshot read")
	}
	clock = now.Add(30 * time.Minute)
	for _, replacement := range []accounts.Account{
		{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode, Token: "replacement", AccountID: account.AccountID},
		{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode, Token: account.Token, AccountID: "other-workspace"},
	} {
		ref.mu.Lock()
		ref.accounts = []accounts.Account{replacement}
		ref.mu.Unlock()
		if ref.withSubscriptionMetadata(status)[0].Subscription != nil {
			t.Fatal("metadata crossed a credential or workspace boundary")
		}
	}
	ref.mu.Lock()
	ref.accounts = nil
	ref.mu.Unlock()
	if ref.withSubscriptionMetadata(status)[0].Subscription != nil {
		t.Fatal("removed account retained metadata")
	}
}

func TestSubscriptionHonorsDurableQuotaRetryAfter(t *testing.T) {
	account := accounts.Account{ID: "fixture", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture-token", AccountID: "workspace"}
	now := time.Now().UTC()
	ref := NewAccountRef(accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}, []accounts.Account{account}, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("billing contacted provider during the quota telemetry hold")
		return nil, context.Canceled
	})})
	ref.collectionNow = func() time.Time { return now }
	claim, err := ref.claimUsageCollection(account, "usage")
	if err != nil {
		t.Fatal(err)
	}
	ref.completeUsageCollection(claim, account, nil, &accounts.CodexUsageThrottleError{Status: "429 Too Many Requests", RetryAt: now.Add(30 * time.Second)})
	ref.refreshSubscriptionMetadata(t.Context())
	rows := ref.withSubscriptionMetadata([]AccountUsageStatus{{AccountStatus: AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode}}})
	if rows[0].SubscriptionObservation.State != accounts.ObservationCooldown || !rows[0].SubscriptionObservation.NextAttemptAt.Equal(now.Add(30*time.Second)) {
		t.Fatal("durable quota Retry-After was not projected independently for billing")
	}
}

func TestSubscriptionFailureSurvivesRoutineTokenRefresh(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			account := accounts.Account{ID: "fixture", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture-token", AccountID: "workspace"}
			clock := time.Now().UTC()
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(subscriptionFixture))}, nil
				}
				return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})}
			ref := NewAccountRef(accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}, []accounts.Account{account}, client)
			ref.collectionNow = func() time.Time { return clock }
			status := []AccountUsageStatus{{AccountStatus: AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode}}}
			ref.refreshSubscriptionMetadata(t.Context())
			clock = clock.Add(2 * time.Hour)
			ref.refreshSubscriptionMetadata(t.Context())
			before := ref.withSubscriptionMetadata(status)[0]
			account.Token = "rotated-token"
			ref.replace(account)
			after := ref.withSubscriptionMetadata(status)[0]
			if before.Subscription == nil || after.Subscription == nil || !after.Subscription.ObservedAt.Equal(before.Subscription.ObservedAt) || !after.SubscriptionObservation.NextAttemptAt.Equal(before.SubscriptionObservation.NextAttemptAt) {
				t.Fatal("routine token refresh lost billing evidence or bypassed its retry")
			}
			ref.refreshSubscriptionMetadata(t.Context())
			if calls != 2 {
				t.Fatal("routine token refresh bypassed the billing failure cadence")
			}
		})
	}
}

func TestSubscriptionConcurrentCompletionsWaitForPublication(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	var all []accounts.Account
	for i := range 4 {
		all = append(all, accounts.Account{ID: fmt.Sprint(i), Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture", AccountID: "workspace"})
	}
	started := make(chan struct{}, len(all))
	release := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		started <- struct{}{}
		<-release
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(subscriptionFixture))}, nil
	})}
	ref := NewAccountRef(store, all, client)
	var workers sync.WaitGroup
	workers.Add(1)
	go func() { defer workers.Done(); ref.refreshSubscriptionMetadata(t.Context()) }()
	for range all {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("billing requests did not start")
		}
	}
	lock, err := lockAccountImportTransaction(t.Context(), store.StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	time.Sleep(50 * time.Millisecond)
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	workers.Wait()
	for _, account := range all {
		record, ok := ref.subscriptionRecord(account, "subscription")
		if !ok || record.Status == nil || record.Status.Subscription == nil || !record.Meta.ObservedAt.Equal(record.Status.Subscription.ObservedAt) {
			t.Fatal("concurrent billing completion lost its atomic publication")
		}
	}
}

func TestSubscriptionPeerCannotOverwriteRotatedCodexGrant(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	stored := accounts.StoredCodexAccount{Email: "fixture", Provider: accounts.ProviderCodex, Auth: accounts.CodexAuthFile{AuthMode: "chatgpt", Tokens: &accounts.CodexTokens{AccessToken: "old-token", AccountID: "workspace"}}}
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	account, _ := stored.Account(stored.SourcePath(store))
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(subscriptionFixture))}, nil
	})}
	active := NewAccountRef(store, []accounts.Account{account}, client)
	peer := NewAccountRef(store, []accounts.Account{account}, client)
	active.refreshSubscriptionMetadata(t.Context())
	stored.Auth.Tokens.AccessToken = "rotated-token"
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	current, _ := stored.Account(stored.SourcePath(store))
	active.replace(current)
	if _, err := peer.claimUsageCollection(account, "subscription"); err == nil {
		t.Fatal("a peer claimed a billing record after its grant was rotated")
	}
	peer.refreshSubscriptionMetadata(t.Context())
	record, ok := active.subscriptionRecord(current, "subscription")
	if calls != 1 || !ok || record.Status == nil || record.Status.Subscription == nil {
		t.Fatal("a peer with the previous grant reset the migrated billing cache")
	}
}
