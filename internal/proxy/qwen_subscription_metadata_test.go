package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentqwen "oddparts.dev/subrouter/internal/agents/qwen"
)

func TestQwenSubscriptionMetadataFollowsConsoleCredential(t *testing.T) {
	expires := time.Now().AddDate(0, 1, 0).Truncate(time.Millisecond)
	ref, account, refresh := qwenSubscriptionMetadataFixture(t, func(api string) (int, string) {
		return qwenSubscriptionMetadataResponse(api, "VALID", expires)
	})
	refresh()
	row := AccountUsageStatus{AccountStatus: AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode}}
	if first := ref.withSubscriptionMetadata([]AccountUsageStatus{row})[0]; first.Subscription == nil || !first.Subscription.ExpiresAt.Equal(expires) {
		t.Fatalf("initial subscription = %+v", first.Subscription)
	}
	if err := agentqwen.SaveConsoleCredentialIn(ref.qwenRoot(), account.ID, agentqwen.ConsoleCredential{AccessToken: "replacement-console"}); err != nil {
		t.Fatal(err)
	}
	if after := ref.withSubscriptionMetadata([]AccountUsageStatus{row})[0]; after.Subscription != nil || after.SubscriptionObservation.State != accounts.ObservationUnknown {
		t.Fatalf("replaced console grant exposed old subscription = %+v, observation = %+v", after.Subscription, after.SubscriptionObservation)
	}
}

func TestQwenSubscriptionMetadataSurvivesQuotaFailure(t *testing.T) {
	expires := time.Now().AddDate(0, 1, 0).Truncate(time.Millisecond)
	quotaFails := false
	ref, account, refresh := qwenSubscriptionMetadataFixture(t, func(api string) (int, string) {
		if quotaFails && !strings.HasSuffix(api, "/subscription") {
			return http.StatusBadGateway, "unavailable"
		}
		status := "VALID"
		if quotaFails {
			status = "UNRECOGNIZED"
		}
		return qwenSubscriptionMetadataResponse(api, status, expires)
	})
	refresh()
	row := AccountUsageStatus{AccountStatus: AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode}}
	if initial := ref.withSubscriptionMetadata([]AccountUsageStatus{row})[0]; initial.Subscription == nil || initial.Subscription.Status != "valid" || !initial.Subscription.ExpiresAt.Equal(expires) {
		t.Fatalf("initial subscription = %+v", initial.Subscription)
	}
	quotaFails = true
	expires = expires.AddDate(0, 1, 0)
	refresh()
	latest := ref.withSubscriptionMetadata([]AccountUsageStatus{row})[0]
	if latest.Subscription == nil || !latest.Subscription.ExpiresAt.Equal(expires) || latest.Subscription.Status != "" || latest.SubscriptionObservation.State != accounts.ObservationFresh {
		t.Fatalf("subscription after quota failure = %+v, observation = %+v", latest.Subscription, latest.SubscriptionObservation)
	}
}

func qwenSubscriptionMetadataFixture(t *testing.T, response func(string) (int, string)) (*AccountRef, accounts.Account, func()) {
	t.Helper()
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "codex", "accounts")}
	stored := accounts.StoredCodexAccount{
		Email: "qwen-token:work", Provider: accounts.ProviderQwenToken,
		Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: "inference-key"},
	}
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	account, ok := stored.Account(stored.SourcePath(store))
	if !ok {
		t.Fatal("stored Qwen account was not loadable")
	}
	client := &http.Client{Transport: qwenConsoleRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		status, body := response(req.URL.Query().Get("api"))
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	ref := NewAccountRef(store, []accounts.Account{account}, client)
	if err := agentqwen.SaveConsoleCredentialIn(ref.qwenRoot(), account.ID, agentqwen.ConsoleCredential{AccessToken: "initial-console"}); err != nil {
		t.Fatal(err)
	}
	clock := time.Now()
	ref.collectionNow = func() time.Time { return clock }
	refresh := func() {
		ctx := context.WithValue(t.Context(), unknownAPIKeyUpstreamsKey{}, true)
		ref.keyedAPIUsageStatus(ctx, stored, AccountUsageStatus{AccountStatus: AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode}})
		clock = clock.Add(10 * time.Minute)
	}
	return ref, account, refresh
}

func qwenSubscriptionMetadataResponse(api, status string, expires time.Time) (int, string) {
	switch {
	case strings.HasSuffix(api, "/subscription"):
		return http.StatusOK, fmt.Sprintf(`{"specCode":"pro","status":%q,"instanceCode":"fixture","endTime":%d}`, status, expires.UnixMilli())
	case strings.HasSuffix(api, "/addon/summary"):
		return http.StatusOK, `{"remainingCredits":0,"totalCredits":0}`
	default:
		return http.StatusOK, `{"per1WeekPercentage":0.25}`
	}
}
