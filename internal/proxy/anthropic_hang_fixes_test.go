package proxy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
	"oddparts.dev/subrouter/session"
)

// The outbound transport streams responses, so it must not have an overall
// deadline — but the wait for response headers has to be bounded, or an
// upstream that accepts a request and goes silent holds the client request,
// its goroutine, and its upload-limiter slot forever.
func TestOutboundTransportBoundsResponseHeaderWait(t *testing.T) {
	transport := NewOutboundTransport()
	if transport.ResponseHeaderTimeout <= 0 {
		t.Fatal("outbound transport has no ResponseHeaderTimeout; a header blackhole hangs requests forever")
	}
}

// Ordinary-sized POSTs must not contend for the upload limiter. Large POSTs
// release their slot after the request body is uploaded, before a long
// response finishes, so a slow turn cannot block another upload.
func TestSmallPostsBypassUploadLimiter(t *testing.T) {
	limiter := make(chan struct{}, 1)
	limiter <- struct{}{} // limiter fully occupied

	served := false
	transport := replayablePostRetryTransport{
		base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			served = true
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
		maxAttempts: 1,
		limiter:     limiter,
	}

	small, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.invalid/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	small.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(`{}`)), nil }
	response, err := transport.RoundTrip(small)
	if err != nil {
		t.Fatalf("small POST should bypass a full limiter, got %v", err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if !served {
		t.Fatal("small POST never reached the base transport")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	bigBody := strings.Repeat("x", replayablePostLimiterMinBytes)
	big, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.invalid/v1/messages", strings.NewReader(bigBody))
	if err != nil {
		t.Fatal(err)
	}
	big.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(bigBody)), nil }
	bigResponse, err := transport.RoundTrip(big)
	if err == nil {
		_ = bigResponse.Body.Close()
		t.Fatal("large POST should wait on the full limiter and fail on context timeout")
	}
}

func TestLargePostReleasesUploadLimiterBeforeResponse(t *testing.T) {
	limiter := make(chan struct{}, 1)
	uploaded := make(chan struct{})
	allowResponse := make(chan struct{})
	var calls atomic.Int32
	transport := replayablePostRetryTransport{
		base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			call := calls.Add(1)
			if _, err := io.Copy(io.Discard, req.Body); err != nil {
				return nil, err
			}
			if call == 1 {
				close(uploaded)
				<-allowResponse
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
		maxAttempts: 1,
		limiter:     limiter,
	}
	body := strings.Repeat("x", replayablePostLimiterMinBytes)
	first, err := http.NewRequest(http.MethodPost, "https://example.invalid/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	first.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
	firstDone := make(chan error, 1)
	go func() {
		response, roundTripErr := transport.RoundTrip(first)
		if response != nil {
			_ = response.Body.Close()
		}
		firstDone <- roundTripErr
	}()
	<-uploaded

	second, err := http.NewRequest(http.MethodPost, "https://example.invalid/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	second.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
	secondDone := make(chan error, 1)
	go func() {
		response, roundTripErr := transport.RoundTrip(second)
		if response != nil {
			_ = response.Body.Close()
		}
		secondDone <- roundTripErr
	}()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("second upload failed after first body completed: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("second upload stayed queued behind first response")
	}
	close(allowResponse)
	if err := <-firstDone; err != nil {
		t.Fatalf("first request failed: %v", err)
	}
}

func TestLargePostKeepsUploadLimiterUntilBodyClose(t *testing.T) {
	limiter := make(chan struct{}, 1)
	firstReturned := make(chan struct{})
	firstBody := make(chan io.ReadCloser, 1)
	var calls atomic.Int32
	transport := replayablePostRetryTransport{
		base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				firstBody <- req.Body
				close(firstReturned)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			if _, err := io.Copy(io.Discard, req.Body); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
		maxAttempts: 1,
		limiter:     limiter,
	}
	body := strings.Repeat("x", replayablePostLimiterMinBytes)
	newRequest := func(ctx context.Context) *http.Request {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.invalid/v1/messages", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
		return req
	}
	firstDone := make(chan error, 1)
	go func() {
		response, err := transport.RoundTrip(newRequest(context.Background()))
		if response != nil {
			_ = response.Body.Close()
		}
		firstDone <- err
	}()
	<-firstReturned

	secondCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	secondDone := make(chan error, 1)
	go func() {
		response, err := transport.RoundTrip(newRequest(secondCtx))
		if response != nil {
			_ = response.Body.Close()
		}
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		t.Fatalf("second upload ran while first body was still open, err=%v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := (<-firstBody).Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-firstDone; err != nil {
		t.Fatalf("first request failed: %v", err)
	}
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("second request failed after first body closed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second request did not finish after first body closed")
	}
}

// A panic inside the score refresh must release the refresh claim; before,
// the swallowed panic left refreshing=true forever and usage scores froze
// for the life of the process.
func TestUsageRefreshReleasesClaimOnPanic(t *testing.T) {
	accountStore := accounts.CodexStore{Dir: t.TempDir()}
	if err := accountStore.SaveStored(proxyStoredOAuthAccount("acct@example.com", "acct", time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	loaded, err := accountStore.List()
	if err != nil {
		t.Fatal(err)
	}
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	schedulerRef.SetUpdatedAt(time.Time{})
	server := Server{
		AccountRef:    NewAccountRef(accountStore, loaded, nil),
		SchedulerRef:  schedulerRef,
		UsageScoreTTL: time.Nanosecond,
		ScoreAccounts: func(context.Context, []accounts.Account) ([]selectacct.Score, int) {
			panic("boom")
		},
	}
	func() {
		defer func() { _ = recover() }()
		server.refreshUsageScoresIfStale(context.Background())
	}()

	refreshed := false
	server.ScoreAccounts = func(context.Context, []accounts.Account) ([]selectacct.Score, int) {
		refreshed = true
		return []selectacct.Score{{AccountID: "acct@example.com", Headroom: 0.5, ShortHeadroom: 0.5}}, 1
	}
	schedulerRef.SetUpdatedAt(time.Time{})
	server.refreshUsageScoresIfStale(context.Background())
	if !refreshed {
		t.Fatal("refresh claim was never released after a panic; usage scores are frozen")
	}
}

// With the whole Claude OAuth pool exhausted, a sticky session must fail
// selection directly (routing to the fallback chain) instead of logging a
// "rerouting" to another exhausted account that is never persisted — that
// false log repeated once per request for as long as the pool stayed cooked.
func TestClaudeExhaustedPoolStickyFailsWithoutRerouteLog(t *testing.T) {
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put("claude", "session-1", "a@example.com", ""); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	server := Server{
		Accounts: []accounts.Account{
			{ID: "a@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-a"},
			{ID: "b@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok-b"},
		},
		Sessions: store,
		SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler([]selectacct.Score{
			{AccountID: "a@example.com", Provider: accounts.ProviderClaude, Headroom: 0, ShortHeadroom: 0},
			{AccountID: "b@example.com", Provider: accounts.ProviderClaude, Headroom: 0, ShortHeadroom: 0},
		})),
		Logger:       slog.New(slog.NewTextHandler(&logBuf, nil)),
		MaxBodyBytes: 1024,
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://subrouter.test/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Subrouter-Agent", "claude")
	req.Header.Set("X-Subrouter-Session", "session-1")
	if _, _, _, err := server.accountForSessionProvider(accounts.ProviderClaude, "claude", "session-1", req); err == nil {
		t.Fatal("expected selection to fail with the whole pool exhausted")
	}
	if strings.Contains(logBuf.String(), "rerouting cold sticky session") {
		t.Fatalf("logged a reroute that never happens:\n%s", logBuf.String())
	}
	assignment, ok := store.Get("claude", "session-1")
	if !ok || assignment.AccountID != "a@example.com" {
		t.Fatalf("sticky assignment = %+v, want unchanged a@example.com", assignment)
	}
}
