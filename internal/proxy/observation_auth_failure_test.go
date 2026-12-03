package proxy

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestUsageCollectionBoundsAuthFailureWithoutLosingClassification(t *testing.T) {
	transport := &countingTransport{responses: func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized",
			Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")),
		}
	}}
	ref := &AccountRef{store: accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}}
	client := &http.Client{Transport: transport}
	account := accounts.Account{ID: "claude-a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "token-a"}
	_, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
	if err == nil {
		t.Fatal("expected auth error")
	}
	first := transport.calls
	if first == 0 || !authLikeUsageError(err.Error()) {
		t.Fatalf("first auth failure did not propagate: calls=%d err=%v", first, err)
	}
	for _, reader := range []*AccountRef{ref, {store: ref.store}} {
		_, fresh, err := reader.FetchUsageWindowsCached(context.Background(), client, account)
		if err == nil || !authLikeUsageError(err.Error()) || fresh || transport.calls != first {
			t.Fatalf("cached auth failure lost classification or made a request: calls=%d first=%d fresh=%t err=%v", transport.calls, first, fresh, err)
		}
		meta := reader.usageObservation(account, time.Time{})
		if meta.State != accounts.ObservationUnavailable || meta.Failure == nil || meta.Failure.Kind != "authentication" || meta.Failure.HTTPStatus != http.StatusUnauthorized || meta.AttemptedAt.IsZero() || !meta.ObservedAt.IsZero() {
			t.Fatalf("cached auth failure lost its observation metadata: %+v", meta)
		}
	}
	next := ref.collectionClock().Add(claudeUsageCollectionInterval + time.Minute)
	ref.collectionNow = func() time.Time { return next }
	_, _, err = ref.FetchUsageWindowsCached(context.Background(), client, account)
	if err == nil || !authLikeUsageError(err.Error()) || transport.calls <= first {
		t.Fatalf("authorized retry after cadence did not propagate auth failure: calls=%d first=%d err=%v", transport.calls, first, err)
	}
}

func TestRemovedClaudeCollectionCannotRestoreFailureMetadata(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(map[bool]string{false: "removed", true: "replaced"}[replace], func(t *testing.T) {
			account := accounts.Account{ID: "fixture", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "old"}
			ref := NewAccountRef(accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}, []accounts.Account{account}, nil)
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				ref.mu.Lock()
				ref.accounts = nil
				if replace {
					replacement := account
					replacement.Token = "replacement"
					ref.accounts = []accounts.Account{replacement}
				}
				ref.mu.Unlock()
				return &http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized", Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})}
			if _, _, _, err := ref.fetchClaudeUsageWithBudget(t.Context(), client, account); err == nil {
				t.Fatal("fixture did not observe old provider failure")
			}
			ref.usageWindowsMu.Lock()
			_, remembered := ref.usageObservations[account.ID+"\x00"+string(account.Provider)]
			ref.usageWindowsMu.Unlock()
			if remembered {
				t.Fatal("old login restored failure metadata after removal or replacement")
			}
		})
	}
}
