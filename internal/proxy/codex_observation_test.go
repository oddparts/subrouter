package proxy

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
)

func TestCodexStatusRefreshHonorsQuotaRetryAfter(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true}
	stored := proxyStoredOAuthAccount("acct@example.com", "acct", time.Now().Add(time.Hour))
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	client := &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests",
			Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{"Retry-After": {"3600"}}, Request: req,
		}, nil
	})}
	ref := NewAccountRef(store, loaded, client)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	for range 2 {
		rows := ref.UsageStatusesFresh(t.Context())
		if len(rows) != 1 {
			t.Fatalf("status rows = %d, want 1", len(rows))
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider requests = %d, want 1", got)
	}
	rows, _ := ref.UsageStatusSnapshot()
	if meta := rows[0].UsageObservation; meta == nil || meta.State != accounts.ObservationCooldown || time.Until(meta.NextAttemptAt) < 59*time.Minute {
		t.Fatalf("quota observation = %+v, want provider cooldown", meta)
	}
}

func TestAccountStatusReadDoesNotRenewExpiredCredential(t *testing.T) {
	store := accounts.CodexStore{Dir: t.TempDir(), DisableActiveAuthSync: true}
	stored := proxyStoredOAuthAccount("acct@example.com", "acct", time.Now().Add(-time.Hour))
	if err := store.SaveStored(stored); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	client := &http.Client{Transport: proxyRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized",
			Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}, Request: req,
		}, nil
	})}
	ref := NewAccountRef(store, loaded, client)
	ref.claudeStore = agentclaude.Store{Dir: t.TempDir()}
	rows := ref.Statuses(t.Context(), false)
	if len(rows) != 1 || rows[0].AuthChecked {
		t.Fatalf("account status = %+v, want one unverified account", rows)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("account status made %d provider requests", got)
	}
}
