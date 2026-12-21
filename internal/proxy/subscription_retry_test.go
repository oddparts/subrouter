package proxy

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestSubscriptionRetryAfterSurvivesReplacement(t *testing.T) {
	original := accounts.Account{ID: "fixture", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "old-grant", AccountID: "workspace"}
	replacement := original
	replacement.Token = "new-grant"
	now := time.Now().UTC().Truncate(time.Second)
	retryAt := now.Add(30 * time.Second)
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": {retryAt.Format(http.TimeFormat)}},
			Body:       io.NopCloser(strings.NewReader("{}")),
		}, nil
	})}
	ref := NewAccountRef(accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}, []accounts.Account{original}, client)
	ref.collectionNow = func() time.Time { return now }
	ref.refreshSubscriptionMetadata(t.Context())
	record, ok := ref.subscriptionRecord(original, "subscription")
	if !ok || !record.Meta.NextAttemptAt.After(retryAt) {
		t.Fatal("fixture requires a local cadence longer than the provider hold")
	}

	assertDeferred := func() {
		t.Helper()
		_, err := ref.claimUsageCollection(replacement, "subscription")
		var deferred *usageCollectionDeferred
		if !errors.As(err, &deferred) || !deferred.meta.NextAttemptAt.Equal(retryAt) {
			t.Fatalf("replacement must wait until %v, claim returned %v", retryAt, err)
		}
	}
	assertDeferred()
	ref.invalidateReplacedAccountUsage([]accounts.Account{original}, []accounts.Account{replacement})
	assertDeferred()
	now = retryAt
	if _, err := ref.claimUsageCollection(replacement, "subscription"); err != nil {
		t.Fatalf("replacement remained blocked after the provider hold: %v", err)
	}
}
