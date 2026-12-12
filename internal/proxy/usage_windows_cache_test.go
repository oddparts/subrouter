package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

// Real collection requires an owned durable scope even when HTTP is stubbed.
func usageCollectionTestRef(t *testing.T) *AccountRef {
	t.Helper()
	ref := &AccountRef{store: accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}}
	joinTestAccountRefHealthWrites(t, ref)
	return ref
}

func advanceUsageCollectionTestClock(ref *AccountRef, advance time.Duration) {
	now := ref.collectionClock().Add(advance)
	ref.collectionNow = func() time.Time { return now }
}

type countingTransport struct {
	calls     int
	responses func() *http.Response
}

type invalidationRaceTransport struct {
	firstStarted  chan struct{}
	releaseFirst  chan struct{}
	secondStarted chan struct{}
	mu            sync.Mutex
	calls         int
}

func (t *invalidationRaceTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.calls++
	call := t.calls
	t.mu.Unlock()
	if call == 1 {
		close(t.firstStarted)
		<-t.releaseFirst
		return codexUsageResponseForTest(10), nil
	}
	close(t.secondStarted)
	return codexUsageResponseForTest(20), nil
}

func codexUsageResponseForTest(usedPercent float64) *http.Response {
	body := fmt.Sprintf(`{"rate_limit":{"primary_window":{"used_percent":%.1f,"limit_window_seconds":18000}}}`, usedPercent)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls++
	return c.responses(), nil
}

func claudeUsageOK() *http.Response {
	body := `{"five_hour":{"utilization":40.0,"resets_at":"2030-01-01T00:00:00+00:00"},"seven_day":{"utilization":10.0,"resets_at":"2030-01-02T00:00:00+00:00"}}`
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func claudeUsage429() *http.Response {
	return &http.Response{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}}
}

func TestFetchUsageWindowsCachedServesFromCacheWithinTTL(t *testing.T) {
	transport := &countingTransport{responses: claudeUsageOK}
	ref := usageCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := accounts.Account{ID: "a@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
	for i := 0; i < 3; i++ {
		windows, fresh, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
		if err != nil || len(windows) == 0 {
			t.Fatalf("call %d: windows=%v err=%v", i, windows, err)
		}
		if !fresh {
			t.Fatalf("call %d: within-TTL cache should report fresh", i)
		}
	}
	if transport.calls != 2 {
		t.Fatalf("upstream calls = %d, want 2 (usage fetch plus one Fable probe; cache should absorb repeats)", transport.calls)
	}
}

func TestFetchUsageWindowsCachedNoticesQuotaResetAfterOneMinute(t *testing.T) {
	for _, provider := range []accounts.Provider{accounts.ProviderClaude, accounts.ProviderCodex} {
		t.Run(string(provider), func(t *testing.T) {
			used := float64(100)
			transport := &countingTransport{responses: func() *http.Response {
				if provider == accounts.ProviderClaude {
					return claudeFullUsageResponse(used)
				}
				return codexUsageResponseForTest(used)
			}}
			ref := usageCollectionTestRef(t)
			clock := time.Now()
			ref.collectionNow = func() time.Time { return clock }
			client := &http.Client{Transport: transport}
			account := accounts.Account{ID: "reset@example.com", Provider: provider, AuthMode: accounts.AuthModeOAuth, Token: "fixture"}
			windows, _, err := ref.FetchUsageWindowsCached(t.Context(), client, account)
			if err != nil || len(windows) == 0 || windows[0].UsedPercent != 100 {
				t.Fatalf("initial exhausted quota: windows=%+v err=%v", windows, err)
			}
			calls := transport.calls
			used = 0
			if _, _, err := ref.FetchUsageWindowsCached(t.Context(), client, account); err != nil || transport.calls != calls {
				t.Fatalf("repeated read bypassed cache: calls=%d err=%v", transport.calls, err)
			}
			clock = clock.Add(time.Minute)
			ref.usageWindowsMu.Lock()
			key := account.ID + "\x00" + string(provider)
			entry := ref.usageWindows[key]
			entry.at = time.Now().Add(-time.Minute)
			ref.usageWindows[key] = entry
			ref.usageWindowsMu.Unlock()

			windows, fresh, err := ref.FetchUsageWindowsCached(t.Context(), client, account)
			if err != nil || !fresh || len(windows) == 0 || windows[0].UsedPercent != 0 {
				t.Fatalf("reset still hidden after one minute: windows=%+v fresh=%t err=%v", windows, fresh, err)
			}
		})
	}
}

func TestPassiveExhaustionShortensOnlySuccessfulCollectionCadence(t *testing.T) {
	for _, state := range []string{"healthy", "cooldown", "failed", "inflight"} {
		t.Run(state, func(t *testing.T) {
			transport := &countingTransport{responses: func() *http.Response { return claudeFullUsageResponse(0) }}
			ref := usageCollectionTestRef(t)
			clock := time.Now()
			ref.collectionNow = func() time.Time { return clock }
			account := accounts.Account{ID: "reset@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fixture"}
			ref.accounts = []accounts.Account{account}
			client := &http.Client{Transport: transport}
			if _, _, err := ref.FetchUsageWindowsCached(t.Context(), client, account); err != nil {
				t.Fatal(err)
			}
			if state != "healthy" {
				clock = clock.Add(11 * time.Minute)
				claim, err := ref.claimUsageCollection(account)
				if err != nil {
					t.Fatal(err)
				}
				if state != "inflight" {
					message := "provider unavailable"
					if state == "cooldown" {
						message = "usage fetch failed: 429 Too Many Requests"
					}
					ref.completeUsageCollection(claim, account, nil, errors.New(message))
				}
			}
			header := passiveClaudeHeader("5h", "1")
			header.Set("Anthropic-Ratelimit-Unified-5h-Status", "rejected")
			if _, ok, _, _ := ref.observeClaudeQuotaHeaders(account, header, clock.Add(time.Second)); !ok {
				t.Fatal("passive response did not record exhausted quota")
			}
			ref.usageWindowsMu.Lock()
			key := account.ID + "\x00" + string(account.Provider)
			entry := ref.usageWindows[key]
			entry.at = time.Now().Add(-time.Minute)
			ref.usageWindows[key] = entry
			ref.usageWindowsMu.Unlock()
			clock = clock.Add(time.Minute)
			windows, fresh, err := ref.FetchUsageWindowsCached(t.Context(), client, account)
			if state == "healthy" {
				if err != nil || !fresh || len(windows) == 0 || windows[0].UsedPercent != 0 || transport.calls != 2 {
					t.Fatalf("passive exhaustion retained healthy polling delay: windows=%+v fresh=%t calls=%d err=%v", windows, fresh, transport.calls, err)
				}
			} else if fresh || transport.calls != 1 {
				t.Fatalf("passive response bypassed %s hold: fresh=%t calls=%d err=%v", state, fresh, transport.calls, err)
			}
		})
	}
}

func TestCachedUsageRechecksPassiveClaudeModelExhaustion(t *testing.T) {
	account := passiveClaudeAccount("fixture", "fixture")
	ref := usageCollectionTestRef(t)
	peer := account
	peer.ID = "claude-peer"
	ref.accounts = []accounts.Account{account, peer}
	clock := time.Now()
	ref.collectionNow = func() time.Time { return clock }

	transport := &supplementalProbeCounter{primaryUsed: 10, primaryIncludesFable: true, primaryFableUsed: 20}
	client := &http.Client{Transport: transport}
	if _, _, err := ref.FetchUsageWindowsCached(t.Context(), client, account); err != nil {
		t.Fatal(err)
	}

	header := passiveClaudeHeader("7d_oi", "1")
	header.Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
	if _, ok, _, _ := ref.observeClaudeQuotaHeaders(account, header, time.Now()); !ok {
		t.Fatal("missing exhausted Fable quota from passive response")
	}
	windows, _, err := ref.FetchUsageWindowsCached(t.Context(), client, account)
	fable, ok := fableUsageWindow(windows)
	if err != nil || !ok || fable.UsedPercent != 100 || transport.usageCalls != 1 {
		t.Fatalf("cached read did not serve exhausted Fable quota: usage=%+v calls=%d err=%v", fable, transport.usageCalls, err)
	}

	clock = clock.Add(90 * time.Second)
	ref.usageWindowsMu.Lock()
	key := account.ID + "\x00" + string(account.Provider)
	entry := ref.usageWindows[key]
	entry.at = entry.at.Add(-90 * time.Second)
	ref.usageWindows[key] = entry
	supplementalKey := claudeSupplementalCacheKey(account)
	supplemental := ref.claudeSupplemental[supplementalKey]
	supplemental.at = supplemental.at.Add(-90 * time.Second)
	ref.claudeSupplemental[supplementalKey] = supplemental
	ref.usageWindowsMu.Unlock()

	if _, _, err := ref.FetchUsageWindowsCached(t.Context(), client, peer); err != nil {
		t.Fatalf("peer refresh: %v", err)
	}
	transport.primaryFableUsed = 30
	windows, fresh, err := ref.FetchUsageWindowsCached(t.Context(), client, account)
	fable, ok = fableUsageWindow(windows)
	if err != nil || !fresh || !ok || fable.UsedPercent != 30 || transport.usageCalls != 3 {
		t.Fatalf("cached read did not verify recovered Fable quota: usage=%+v fresh=%t calls=%d err=%v", fable, fresh, transport.usageCalls, err)
	}
}

func TestFetchUsageWindowsCachedFallsBackToLastGoodOn429(t *testing.T) {
	transport := &countingTransport{responses: claudeUsageOK}
	ref := usageCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := accounts.Account{ID: "a@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	// Expire the freshness window but keep the entry as last-good.
	key := account.ID + "\x00" + string(account.Provider)
	ref.usageWindowsMu.Lock()
	entry := ref.usageWindows[key]
	entry.at = entry.at.Add(-usageWindowsTTL - 1)
	ref.usageWindows[key] = entry
	ref.usageWindowsMu.Unlock()
	advanceUsageCollectionTestClock(ref, claudeUsageCollectionInterval+time.Minute)
	beforeThrottle := transport.calls
	transport.responses = claudeUsage429
	windows, fresh, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
	if err != nil {
		t.Fatalf("transient 429 should serve last-good, got error %v", err)
	}
	if len(windows) == 0 {
		t.Fatal("last-good windows missing")
	}
	if transport.calls <= beforeThrottle {
		t.Fatal("stale fallback did not exercise a new throttled provider response")
	}
	if fresh {
		t.Fatal("stale last-good fallback must report fresh=false so scoring does not trust it")
	}
}

func TestFetchUsageWindowsCachedPropagatesAuthErrors(t *testing.T) {
	transport := &countingTransport{responses: func() *http.Response {
		return &http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized", Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}}
	}}
	ref := usageCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := accounts.Account{ID: "a@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err == nil {
		t.Fatal("auth error should propagate, not be masked")
	}
}

func TestInvalidateUsageWindowsCacheDoesNotJoinOldFlight(t *testing.T) {
	transport := &invalidationRaceTransport{
		firstStarted:  make(chan struct{}),
		releaseFirst:  make(chan struct{}),
		secondStarted: make(chan struct{}),
	}
	ref := usageCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := accounts.Account{ID: "codex@example.com", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "tok"}
	type result struct {
		windows []accounts.UsageWindow
		err     error
	}
	firstResult := make(chan result, 1)
	go func() {
		windows, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
		firstResult <- result{windows: windows, err: err}
	}()
	<-transport.firstStarted

	ref.InvalidateUsageWindowsCache()
	secondResult := make(chan result, 1)
	go func() {
		windows, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
		secondResult <- result{windows: windows, err: err}
	}()
	<-transport.secondStarted
	second := <-secondResult
	close(transport.releaseFirst)
	first := <-firstResult
	if first.err != nil || second.err != nil {
		t.Fatalf("fetch errors: first=%v second=%v", first.err, second.err)
	}
	if len(first.windows) != 1 || first.windows[0].UsedPercent != 10 {
		t.Fatalf("first result = %+v, want old 10%% observation", first.windows)
	}
	if len(second.windows) != 1 || second.windows[0].UsedPercent != 20 {
		t.Fatalf("refreshed result = %+v, want 20%% observation", second.windows)
	}
	ref.usageWindowsMu.Lock()
	entry := ref.usageWindows[account.ID+"\x00"+string(account.Provider)]
	ref.usageWindowsMu.Unlock()
	if len(entry.windows) != 1 || entry.windows[0].UsedPercent != 20 {
		t.Fatalf("cache after old flight = %+v, want refreshed 20%% observation", entry.windows)
	}
}

func TestScoreAccountsKeepsOptimisticScoreOnTransientFailure(t *testing.T) {
	server := Server{
		ScoreAccounts: nil,
		Logger:        nil,
	}
	scores := []selectacct.Score{{AccountID: "a@example.com", Headroom: 1, ShortHeadroom: 1}}
	scoreByID := map[string]int{selectacct.ScoreKey(accounts.ProviderCodex, "a@example.com"): 0}
	// Simulate the error-handling branch directly: transient errors must not
	// zero, auth errors must.
	transientErr := errors.New("usage fetch failed: 429 Too Many Requests")
	if authLikeUsageError(transientErr.Error()) {
		t.Fatal("429 must not classify as auth error")
	}
	authErr := errors.New("usage fetch failed: 401 Unauthorized")
	if !authLikeUsageError(authErr.Error()) {
		t.Fatal("401 must classify as auth error")
	}
	setZeroScore(scores, scoreByID, accounts.ProviderCodex, "a@example.com")
	if scores[0].Headroom != 0 {
		t.Fatal("setZeroScore should zero")
	}
	_ = server
}

func TestPartialHealthyResponseDoesNotRefreshOldExhaustion(t *testing.T) {
	account := passiveClaudeAccount("fixture", "fixture")
	ref := usageCollectionTestRef(t)
	ref.accounts = []accounts.Account{account}
	clock := time.Now()
	ref.collectionNow = func() time.Time { return clock }

	exhausted := passiveClaudeHeader("7d_opus", "1")
	exhausted.Set("Anthropic-Ratelimit-Unified-7d_opus-Status", "rejected")
	if _, ok, _, _ := ref.observeClaudeQuotaHeaders(account, exhausted, clock.Add(-time.Second)); !ok {
		t.Fatal("missing initial Opus exhaustion")
	}
	claim, err := ref.claimUsageCollection(account)
	if err != nil {
		t.Fatal(err)
	}
	ref.completeUsageCollection(claim, account, []accounts.UsageWindow{{Name: "5h", UsedPercent: 10}}, nil)

	healthy := passiveClaudeHeader("7d_oi", "0.4")
	if _, ok, _, _ := ref.observeClaudeQuotaHeaders(account, healthy, clock.Add(time.Second)); !ok {
		t.Fatal("missing later Fable usage")
	}
	clock = clock.Add(time.Minute)
	_, err = ref.claimUsageCollection(account)
	var deferred *usageCollectionDeferred
	if !errors.As(err, &deferred) {
		t.Fatalf("healthy Fable header expedited collection using older Opus exhaustion: %v", err)
	}

	if _, ok, _, _ := ref.observeClaudeQuotaHeaders(account, exhausted, clock.Add(-2*time.Second)); !ok {
		t.Fatal("missing newer Opus exhaustion")
	}
	if _, ok, _, _ := ref.observeClaudeQuotaHeaders(account, healthy, clock.Add(-time.Second)); !ok {
		t.Fatal("missing newer Fable usage")
	}
	if _, err := ref.claimUsageCollection(account); err != nil {
		t.Fatalf("new Opus exhaustion did not expedite collection: %v", err)
	}
}
