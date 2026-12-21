package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
)

type supplementalProbeCounter struct {
	usageCalls           int
	probeCalls           int
	usageThrottle        bool
	usageScopeDenied     bool
	probePrimary         bool
	probeEmpty           bool
	includeSupplemental  bool
	primaryUsed          float64
	primaryIncludesFable bool
	primaryFableUsed     float64
	// probeRejectsPrimary makes the Messages probe answer with exhausted
	// account-wide 5h/7d headers that contradict the usage endpoint.
	probeRejectsPrimary bool
}

func (c *supplementalProbeCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	switch {
	case strings.HasSuffix(req.URL.Path, "/api/oauth/usage"):
		c.usageCalls++
		if c.usageScopeDenied {
			// Anthropic's answer to a setup token, which carries user:inference only.
			body := `{"type":"error","error":{"type":"permission_error","message":"OAuth token does not meet scope requirement user:profile","details":{"error_code":"oauth_scope_insufficient"}}}`
			return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		if c.usageThrottle {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Status:     "429 Too Many Requests",
				Header:     http.Header{"Retry-After": []string{"1800"}},
				Body:       io.NopCloser(strings.NewReader("{}")),
			}, nil
		}
		extra := ""
		if c.primaryIncludesFable {
			extra = fmt.Sprintf(`,"seven_day_oauth_apps":{"utilization":%.1f,"resets_at":"2030-01-03T00:00:00+00:00"}`, c.primaryFableUsed)
		}
		body := fmt.Sprintf(`{"five_hour":{"utilization":%.1f,"resets_at":"2030-01-01T00:00:00+00:00"},"seven_day":{"utilization":12.0,"resets_at":"2030-01-02T00:00:00+00:00"}%s}`, c.primaryUsed, extra)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	case strings.HasSuffix(req.URL.Path, "/v1/messages"):
		c.probeCalls++
		h := make(http.Header)
		if c.probeEmpty {
			// A headerless overload answer carries no limits at all.
			return &http.Response{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", Header: h, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		if c.probePrimary {
			h.Set("anthropic-ratelimit-unified-5h-status", "allowed")
			h.Set("anthropic-ratelimit-unified-5h-utilization", "0.1")
			h.Set("anthropic-ratelimit-unified-5h-reset", fmt.Sprint(time.Now().Add(4*time.Hour).Unix()))
			h.Set("anthropic-ratelimit-unified-7d-status", "allowed")
			h.Set("anthropic-ratelimit-unified-7d-utilization", "0.04")
			h.Set("anthropic-ratelimit-unified-7d-reset", fmt.Sprint(time.Now().Add(72*time.Hour).Unix()))
		}
		if c.includeSupplemental {
			h.Set("anthropic-ratelimit-unified-7d_oi-status", "allowed")
			h.Set("anthropic-ratelimit-unified-7d_oi-utilization", "0.3")
			h.Set("anthropic-ratelimit-unified-7d_oi-reset", fmt.Sprint(time.Now().Add(72*time.Hour).Unix()))
		}
		if c.probeRejectsPrimary {
			h.Set("anthropic-ratelimit-unified-5h-status", "rejected")
			h.Set("anthropic-ratelimit-unified-5h-reset", fmt.Sprint(time.Now().Add(4*time.Hour).Unix()))
			h.Set("anthropic-ratelimit-unified-7d-status", "rejected")
			h.Set("anthropic-ratelimit-unified-7d-reset", fmt.Sprint(time.Now().Add(130*time.Hour).Unix()))
		}
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	default:
		return nil, fmt.Errorf("unexpected upstream request %s", req.URL.Path)
	}
}

// Own collection claims and health persistence exactly as a stored account does.
func claudeCollectionTestRef(t *testing.T) *AccountRef {
	t.Helper()
	now := time.Now()
	ref := &AccountRef{
		store:         accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")},
		collectionNow: func() time.Time { return now },
	}
	joinTestAccountRefHealthWrites(t, ref)
	return ref
}

// Collection cadence and display-cache freshness are separate clocks.
func advanceClaudeCollectionForTest(ref *AccountRef) {
	now := ref.collectionClock().Add(claudeUsageCollectionInterval + time.Minute)
	ref.collectionNow = func() time.Time { return now }
}

func expirePrimaryClaudeUsageForTest(t *testing.T, ref *AccountRef, account accounts.Account) {
	t.Helper()
	key := account.ID + "\x00" + string(account.Provider)
	ref.usageWindowsMu.Lock()
	defer ref.usageWindowsMu.Unlock()
	entry, ok := ref.usageWindows[key]
	if !ok {
		t.Fatal("primary usage cache was never filled")
	}
	entry.at = time.Now().Add(-usageWindowsTTL - time.Second)
	ref.usageWindows[key] = entry
}

func probeAccount() accounts.Account {
	return accounts.Account{ID: "claude-test", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "token-a"}
}

func fableUsageWindow(windows []accounts.UsageWindow) (accounts.UsageWindow, bool) {
	for _, w := range windows {
		if w.Name == agentclaude.FableWindowName {
			return w, true
		}
	}
	return accounts.UsageWindow{}, false
}

func TestClaudeSupplementalProbeReusedAcrossPrimaryUsageRefreshes(t *testing.T) {
	transport := &supplementalProbeCounter{includeSupplemental: true, primaryUsed: 30}
	ref := claudeCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := probeAccount()

	windows, fresh, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
	if err != nil || !fresh {
		t.Fatalf("first fetch fresh=%v err=%v", fresh, err)
	}
	if _, ok := fableUsageWindow(windows); !ok {
		t.Fatal("supplementary usage window missing from first fetch")
	}
	if transport.usageCalls != 1 || transport.probeCalls != 1 {
		t.Fatalf("first fetch usage=%d probe=%d; want 1+1", transport.usageCalls, transport.probeCalls)
	}

	// The primary usage cache expires normally, but only the primary
	// endpoint needs a new request: supplementary evidence is still valid.
	advanceClaudeCollectionForTest(ref)
	expirePrimaryClaudeUsageForTest(t, ref, account)
	transport.primaryUsed = 65
	windows, fresh, err = ref.FetchUsageWindowsCached(context.Background(), client, account)
	if err != nil || !fresh {
		t.Fatalf("second fetch fresh=%v err=%v", fresh, err)
	}
	if transport.usageCalls != 2 || transport.probeCalls != 1 {
		t.Fatalf("second fetch usage=%d probe=%d; want 2+1", transport.usageCalls, transport.probeCalls)
	}
	var primaryFresh bool
	for _, window := range windows {
		if window.Name == "5h" && window.UsedPercent == 65 {
			primaryFresh = true
		}
	}
	if !primaryFresh {
		t.Fatalf("older probe overwrote the new primary 5h usage: %+v", windows)
	}
	if _, ok := fableUsageWindow(windows); !ok {
		t.Fatal("supplementary window was lost on second fetch")
	}
}

func TestClaudeUsageThrottleDoesNotLaunchSupplementalProbe(t *testing.T) {
	transport := &supplementalProbeCounter{usageThrottle: true}
	ref := claudeCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := probeAccount()

	_, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
	if err == nil {
		t.Fatal("expected usage throttle error")
	}
	if transport.usageCalls != 1 || transport.probeCalls != 0 {
		t.Fatalf("throttle launched an unnecessary probe: usage=%d probe=%d", transport.usageCalls, transport.probeCalls)
	}
}

func TestClaudeEmptySupplementalProbeIsNotRepeated(t *testing.T) {
	transport := &supplementalProbeCounter{primaryUsed: 30}
	ref := claudeCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := probeAccount()
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	advanceClaudeCollectionForTest(ref)
	expirePrimaryClaudeUsageForTest(t, ref, account)
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	if transport.usageCalls != 2 || transport.probeCalls != 1 {
		t.Fatalf("empty supplementary evidence triggered a repeated probe: usage=%d probe=%d", transport.usageCalls, transport.probeCalls)
	}
}

func TestClaudeSupplementalReprobesForNewTokenAndAfterReset(t *testing.T) {
	transport := &supplementalProbeCounter{includeSupplemental: true, primaryUsed: 10}
	ref := claudeCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := probeAccount()
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	expirePrimaryClaudeUsageForTest(t, ref, account)
	account.Token = "repaired-token"
	if _, fresh, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil || fresh {
		t.Fatalf("rotated token before collection deadline: fresh=%v err=%v", fresh, err)
	}
	if transport.usageCalls != 1 || transport.probeCalls != 1 {
		t.Fatalf("token rotation bypassed collection deadline: usage=%d probe=%d", transport.usageCalls, transport.probeCalls)
	}
	advanceClaudeCollectionForTest(ref)
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	if transport.probeCalls != 2 {
		t.Fatalf("new credential inherited stale supplementary usage: probes=%d", transport.probeCalls)
	}

	// A reset invalidates only that stale supplementary evidence; the next
	// ordinary primary refresh can request fresh supplementary data.
	cacheKey := claudeSupplementalCacheKey(account)
	ref.usageWindowsMu.Lock()
	entry := ref.claudeSupplemental[cacheKey]
	if len(entry.windows) == 0 {
		ref.usageWindowsMu.Unlock()
		t.Fatal("expected Fable supplementary window")
	}
	entry.windows[0].ResetAt = time.Now().Add(-time.Second)
	ref.claudeSupplemental[cacheKey] = entry
	ref.usageWindowsMu.Unlock()
	advanceClaudeCollectionForTest(ref)
	expirePrimaryClaudeUsageForTest(t, ref, account)
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	if transport.probeCalls != 3 {
		t.Fatalf("expired supplementary window was reused: probes=%d", transport.probeCalls)
	}
	ref.InvalidateUsageWindowsCache()
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	if transport.probeCalls != 3 {
		t.Fatalf("cache invalidation bypassed collection deadline: probes=%d", transport.probeCalls)
	}
	advanceClaudeCollectionForTest(ref)
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	if transport.probeCalls != 4 {
		t.Fatalf("invalidated supplementary evidence was reused after deadline: probes=%d", transport.probeCalls)
	}
}

func TestClaudeExhaustedSupplementalWithoutResetMustReprobe(t *testing.T) {
	ref := &AccountRef{}
	account := probeAccount()
	// A response carrying "rejected" but no reset timestamp can become
	// obsolete at any point. Do not present its 100% usage as fresh for 10m.
	unknownReset := []accounts.UsageWindow{{
		Name:        agentclaude.FableWindowName,
		Feature:     agentclaude.FableFeature,
		UsedPercent: 100,
	}}
	ref.rememberClaudeSupplemental(account, unknownReset)
	if _, ok := ref.cachedClaudeSupplemental(account, time.Now()); ok {
		t.Fatal("100%-used model bucket without a reset must be refreshed")
	}
	knownReset := []accounts.UsageWindow{{
		Name:        agentclaude.FableWindowName,
		Feature:     agentclaude.FableFeature,
		UsedPercent: 100,
		ResetAt:     time.Now().Add(time.Hour),
	}}
	ref.rememberClaudeSupplemental(account, knownReset)
	if _, ok := ref.cachedClaudeSupplemental(account, time.Now()); !ok {
		t.Fatal("an explicit future reset allows reuse until the reset")
	}
}

func TestClaudePrimaryModelWindowSupersedesOlderProbe(t *testing.T) {
	transport := &supplementalProbeCounter{includeSupplemental: true, primaryUsed: 30}
	ref := claudeCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := probeAccount()
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	if transport.probeCalls != 1 {
		t.Fatalf("expected initial supplementary probe; calls=%d", transport.probeCalls)
	}
	// The ordinary usage endpoint starts reporting a newer Fable utilization.
	advanceClaudeCollectionForTest(ref)
	expirePrimaryClaudeUsageForTest(t, ref, account)
	transport.primaryIncludesFable = true
	transport.primaryFableUsed = 85
	windows, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
	if err != nil {
		t.Fatal(err)
	}
	observed, ok := fableUsageWindow(windows)
	if !ok || observed.UsedPercent != 85 {
		t.Fatalf("fresh primary Fable data was ignored: %+v", windows)
	}
	// The next ordinary response omits the optional model window. It should
	// reuse the latest 85%, not resurrect the older probe's 30%.
	advanceClaudeCollectionForTest(ref)
	expirePrimaryClaudeUsageForTest(t, ref, account)
	transport.primaryIncludesFable = false
	windows, _, err = ref.FetchUsageWindowsCached(context.Background(), client, account)
	if err != nil {
		t.Fatal(err)
	}
	observed, ok = fableUsageWindow(windows)
	if !ok || observed.UsedPercent != 85 {
		t.Fatalf("old Fable evidence resurrected after new primary status: %+v", windows)
	}
	if transport.probeCalls != 1 {
		t.Fatalf("latest quota evidence triggered unnecessary model probe: %d", transport.probeCalls)
	}
}

func TestClaudeSupplementalCacheExcludesGlobalAndExtraWindows(t *testing.T) {
	items := []accounts.UsageWindow{
		{Name: "5h", UsedPercent: 45},
		{Name: "7d", UsedPercent: 30},
		{Name: "extra", UsedPercent: 75},
		{Name: agentclaude.FableWindowName, Feature: agentclaude.FableFeature, UsedPercent: 20},
	}
	got := supplementalClaudeWindows(items)
	if len(got) != 1 || got[0].Name != agentclaude.FableWindowName {
		t.Fatalf("supplemental cache captured account-wide or extra-spend status: %+v", got)
	}
}

func TestClaudeMessagesProbeKeepsCadenceAfterQuotaRejection(t *testing.T) {
	account := passiveClaudeAccount("fixture", "fixture")
	ref := claudeCollectionTestRef(t)
	header := passiveClaudeHeader("7d_oi", "1")
	header.Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
	header.Set("Retry-After", "600")
	transport := &countingTransport{responses: func() *http.Response {
		return &http.Response{
			Status:     "429 Too Many Requests",
			StatusCode: http.StatusTooManyRequests,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader("{}")),
		}
	}}
	client := &http.Client{Transport: transport}
	windows, err := ref.claudeFableProbe(t.Context(), client, account)
	fable, ok := fableUsageWindow(windows)
	if err != nil || !ok || fable.UsedPercent != 100 {
		t.Fatalf("probe did not observe exhausted Fable quota: usage=%+v err=%v", fable, err)
	}

	advanceUsageCollectionTestClock(ref, time.Minute)
	_, err = ref.claudeFableProbe(t.Context(), client, account)
	var deferred *usageCollectionDeferred
	if !errors.As(err, &deferred) || transport.calls != 1 {
		t.Fatalf("probe retried before its regular cadence: calls=%d err=%v", transport.calls, err)
	}
}

func TestClaudeUsageRefreshKeepsSupplementalMessagesCadence(t *testing.T) {
	account := probeAccount()
	ref := claudeCollectionTestRef(t)
	transport := &supplementalProbeCounter{primaryUsed: 10}
	header := passiveClaudeHeader("7d_oi", "1")
	header.Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
	header.Set("Retry-After", "600")
	probeCalls := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/messages" {
			probeCalls++
			return &http.Response{
				Status:     "429 Too Many Requests",
				StatusCode: http.StatusTooManyRequests,
				Header:     header,
				Body:       io.NopCloser(strings.NewReader("{}")),
			}, nil
		}
		return transport.RoundTrip(req)
	})}
	windows, fresh, err := ref.FetchUsageWindowsCached(t.Context(), client, account)
	fable, ok := fableUsageWindow(windows)
	if err != nil || !fresh || !ok || fable.UsedPercent != 100 || probeCalls != 1 {
		t.Fatalf("initial exhaustion: usage=%+v fresh=%t probe calls=%d err=%v", fable, fresh, probeCalls, err)
	}

	advanceUsageCollectionTestClock(ref, 90*time.Second)
	expirePrimaryClaudeUsageForTest(t, ref, account)
	key := claudeSupplementalCacheKey(account)
	ref.usageWindowsMu.Lock()
	cached := ref.claudeSupplemental[key]
	cached.at = cached.at.Add(-90 * time.Second)
	ref.claudeSupplemental[key] = cached
	ref.usageWindowsMu.Unlock()
	transport.primaryUsed = 15
	windows, fresh, err = ref.FetchUsageWindowsCached(t.Context(), client, account)
	if err != nil || fresh || len(windows) == 0 || windows[0].UsedPercent != 15 || transport.usageCalls != 2 || probeCalls != 1 {
		t.Fatalf("early usage refresh: windows=%+v fresh=%t usage calls=%d probe calls=%d err=%v",
			windows, fresh, transport.usageCalls, probeCalls, err)
	}
}

func TestDueClaudeMessagesProbeRechecksPassiveExhaustion(t *testing.T) {
	transport := &supplementalProbeCounter{includeSupplemental: true, primaryUsed: 10}
	ref := claudeCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := probeAccount()
	ref.accounts = []accounts.Account{account}
	windows, fresh, err := ref.FetchUsageWindowsCached(t.Context(), client, account)
	fable, ok := fableUsageWindow(windows)
	if err != nil || !fresh || !ok || fable.UsedPercent != 30 || transport.probeCalls != 1 {
		t.Fatalf("initial Fable probe: usage=%+v fresh=%t calls=%d err=%v", fable, fresh, transport.probeCalls, err)
	}

	header := passiveClaudeHeader("7d_oi", "1")
	header.Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
	if _, ok, _, _ := ref.observeClaudeQuotaHeaders(account, header, time.Now()); !ok {
		t.Fatal("missing passive Fable exhaustion")
	}

	advanceUsageCollectionTestClock(ref, 62*time.Second)
	key := claudeSupplementalCacheKey(account)
	ref.usageWindowsMu.Lock()
	cached := ref.claudeSupplemental[key]
	cached.at = cached.at.Add(-61 * time.Second)
	ref.claudeSupplemental[key] = cached
	ref.usageWindowsMu.Unlock()

	transport.primaryUsed = 15
	windows, fresh, err = ref.FetchUsageWindowsCached(t.Context(), client, account)
	fable, ok = fableUsageWindow(windows)
	if err != nil || !fresh || !ok || fable.UsedPercent != 30 || len(windows) == 0 || windows[0].UsedPercent != 15 ||
		transport.usageCalls != 2 || transport.probeCalls != 2 {
		t.Fatalf("due Messages probe did not refresh passive exhaustion: windows=%+v fresh=%t usage calls=%d probe calls=%d err=%v",
			windows, fresh, transport.usageCalls, transport.probeCalls, err)
	}
}

func TestExpiredDurableClaudeMessagesWindowIsNotReused(t *testing.T) {
	ref := claudeCollectionTestRef(t)
	account := probeAccount()
	claim, err := ref.claimUsageCollection(account, "messages_probe")
	if err != nil {
		t.Fatal(err)
	}
	reset := ref.collectionClock().Add(time.Second)
	ref.completeUsageCollection(claim, account, []accounts.UsageWindow{{
		Name: agentclaude.FableWindowName, Feature: "fable", UsedPercent: 100, ResetAt: reset,
	}}, nil)
	ref.collectionNow = func() time.Time { return reset }

	transport := &supplementalProbeCounter{primaryUsed: 10}
	client := &http.Client{Transport: transport}
	windows, fresh, err := ref.FetchUsageWindowsCached(t.Context(), client, account)
	if err != nil || len(windows) == 0 || windows[0].UsedPercent != 10 || transport.usageCalls != 1 || transport.probeCalls != 0 {
		t.Fatalf("expected primary usage during the Messages hold: fresh=%t usage=%d Messages=%d err=%v",
			fresh, transport.usageCalls, transport.probeCalls, err)
	}
	if _, ok := fableUsageWindow(windows); ok {
		t.Fatalf("returned Fable quota from before its reset (fresh=%t)", fresh)
	}
}

func TestLongClaudeMessagesRetryAfterWithKnownReset(t *testing.T) {
	account := probeAccount()
	ref := claudeCollectionTestRef(t)
	transport := &supplementalProbeCounter{primaryUsed: 10}
	header := passiveClaudeHeader("7d_oi", "1")
	header.Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
	header.Set("Anthropic-Ratelimit-Unified-7d_oi-Reset", fmt.Sprint(time.Now().Add(time.Hour).Unix()))
	header.Set("Retry-After", "1200")
	probeCalls := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/messages" {
			probeCalls++
			return &http.Response{
				Status:     "429 Too Many Requests",
				StatusCode: http.StatusTooManyRequests,
				Header:     header,
				Body:       io.NopCloser(strings.NewReader("{}")),
			}, nil
		}
		return transport.RoundTrip(req)
	})}
	windows, _, err := ref.FetchUsageWindowsCached(t.Context(), client, account)
	fable, ok := fableUsageWindow(windows)
	if err != nil || !ok || fable.UsedPercent != 100 || probeCalls != 1 {
		t.Fatalf("initial Fable measurement: usage=%+v calls=%d err=%v", fable, probeCalls, err)
	}

	advanceClaudeCollectionForTest(ref)
	expirePrimaryClaudeUsageForTest(t, ref, account)
	key := claudeSupplementalCacheKey(account)
	ref.usageWindowsMu.Lock()
	cached := ref.claudeSupplemental[key]
	cached.at = cached.at.Add(-11 * time.Minute)
	ref.claudeSupplemental[key] = cached
	ref.usageWindowsMu.Unlock()
	if _, _, err := ref.FetchUsageWindowsCached(t.Context(), client, account); err != nil {
		t.Fatal(err)
	}
	if transport.usageCalls != 2 || probeCalls != 1 {
		t.Fatalf("usage calls=%d, Messages calls=%d after 11m; want 2+1 during 20m Retry-After", transport.usageCalls, probeCalls)
	}
	_, err = ref.claimUsageCollection(account, "messages_probe")
	var deferred *usageCollectionDeferred
	if !errors.As(err, &deferred) || deferred.meta.RetrySource != "provider_header" {
		t.Fatalf("expected durable Messages Retry-After, got %v", err)
	}
}

func TestClaudeExhaustedSupplementalRechecksForEarlyReset(t *testing.T) {
	transport := &supplementalProbeCounter{includeSupplemental: true, primaryUsed: 30}
	ref := claudeCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := probeAccount()
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	if transport.probeCalls != 1 {
		t.Fatalf("initial synthetic probe count = %d, want 1", transport.probeCalls)
	}
	key := claudeSupplementalCacheKey(account)
	ref.usageWindowsMu.Lock()
	cached := ref.claudeSupplemental[key]
	if len(cached.windows) != 1 {
		ref.usageWindowsMu.Unlock()
		t.Fatalf("expected one supplementary window, got %+v", cached.windows)
	}
	cached.windows[0].UsedPercent = 100
	cached.windows[0].ResetAt = time.Now().Add(2 * time.Hour)
	cached.at = time.Now()
	ref.claudeSupplemental[key] = cached
	ref.usageWindowsMu.Unlock()

	for i := 0; i < 4; i++ {
		advanceClaudeCollectionForTest(ref)
		expirePrimaryClaudeUsageForTest(t, ref, account)
		windows, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
		if err != nil {
			t.Fatal(err)
		}
		w, ok := fableUsageWindow(windows)
		if !ok || w.UsedPercent != 100 {
			t.Fatalf("refresh %d: expected retained exhaustion until reset; got %+v", i, windows)
		}
	}
	if transport.usageCalls != 5 || transport.probeCalls != 1 {
		t.Fatalf("usage=%d probes=%d; want fresh primary on each pass and only one supplemental probe",
			transport.usageCalls, transport.probeCalls)
	}

	ref.usageWindowsMu.Lock()
	cached = ref.claudeSupplemental[key]
	cached.at = time.Now().Add(-90 * time.Second)
	ref.claudeSupplemental[key] = cached
	ref.usageWindowsMu.Unlock()
	advanceClaudeCollectionForTest(ref)
	expirePrimaryClaudeUsageForTest(t, ref, account)
	windows, fresh, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
	if err != nil {
		t.Fatal(err)
	}
	window, ok := fableUsageWindow(windows)
	if !fresh || !ok || window.UsedPercent >= 100 || transport.probeCalls != 2 {
		t.Fatalf("early model reset stayed hidden: windows=%+v fresh=%t probes=%d", windows, fresh, transport.probeCalls)
	}
}

func TestClaudeHealthySupplementalStillExpiresAfterTTL(t *testing.T) {
	ref := &AccountRef{}
	account := probeAccount()
	ref.rememberClaudeSupplemental(account, []accounts.UsageWindow{{
		Name: agentclaude.FableWindowName, Feature: agentclaude.FableFeature,
		UsedPercent: 40, ResetAt: time.Now().Add(time.Hour),
	}})
	key := claudeSupplementalCacheKey(account)
	ref.usageWindowsMu.Lock()
	value := ref.claudeSupplemental[key]
	value.at = time.Now().Add(-claudeSupplementalProbeTTL - time.Second)
	ref.claudeSupplemental[key] = value
	ref.usageWindowsMu.Unlock()
	if _, ok := ref.cachedClaudeSupplemental(account, time.Now()); ok {
		t.Fatal("healthy model evidence older than TTL must not be treated as fresh")
	}
}

func TestClaudeSupplementalOlderThanPrimaryCadenceIsStale(t *testing.T) {
	transport := &supplementalProbeCounter{includeSupplemental: true, primaryUsed: 30}
	ref := claudeCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := probeAccount()
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	if transport.probeCalls != 1 {
		t.Fatalf("initial synthetic probe count = %d, want 1", transport.probeCalls)
	}
	key := claudeSupplementalCacheKey(account)
	ref.usageWindowsMu.Lock()
	cached := ref.claudeSupplemental[key]
	cached.at = time.Now().Add(-usageWindowsTTL - time.Second)
	ref.claudeSupplemental[key] = cached
	ref.usageWindowsMu.Unlock()

	// The primary endpoint is refreshed, but the reusable model bucket is older
	// than the normal primary cadence. Keep its values for display while
	// withholding a fresh scheduler score until a new model probe observes it.
	advanceClaudeCollectionForTest(ref)
	expirePrimaryClaudeUsageForTest(t, ref, account)
	_, fresh, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
	if err != nil {
		t.Fatal(err)
	}
	if fresh {
		t.Fatal("stale supplemental model evidence was reported as a fresh usage score")
	}
	if transport.usageCalls != 2 || transport.probeCalls != 1 {
		t.Fatalf("stale supplemental evidence changed collection: usage=%d probe=%d; want 2+1", transport.usageCalls, transport.probeCalls)
	}
}

// A setup token carries only user:inference, so the usage endpoint answers 403
// for the token's whole life. Asking again cannot succeed, and Anthropic
// answers a few such calls with a one-hour 429 that then marks a healthy
// account throttled. The Messages probe headers are that account's only
// usage source.
func TestClaudeScopeDeniedUsageEndpointIsNotPolledAgain(t *testing.T) {
	transport := &supplementalProbeCounter{usageScopeDenied: true, probePrimary: true, includeSupplemental: true}
	ref := claudeCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := probeAccount()

	for fetch := 1; fetch <= 3; fetch++ {
		windows, fresh, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
		if err != nil || !fresh {
			t.Fatalf("fetch %d fresh=%v err=%v", fetch, fresh, err)
		}
		var weekly bool
		for _, window := range windows {
			if window.Name == "7d" && window.UsedPercent == 4 {
				weekly = true
			}
		}
		if !weekly {
			t.Fatalf("fetch %d lost the probe's weekly window: %+v", fetch, windows)
		}
		if transport.usageCalls != 1 || transport.probeCalls != fetch {
			t.Fatalf("fetch %d usage=%d probe=%d; want usage=1 probe=%d", fetch, transport.usageCalls, transport.probeCalls, fetch)
		}
		advanceClaudeCollectionForTest(ref)
		expirePrimaryClaudeUsageForTest(t, ref, account)
	}

	// A different credential for the same account may carry the scope.
	account.Token = "oauth-login-token"
	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	if transport.usageCalls != 2 {
		t.Fatalf("new credential inherited the scope denial: usage=%d", transport.usageCalls)
	}
}

// The usage endpoint answers repeated scope-denied calls with a one-hour 429.
// Once the credential is known to lack the scope, that throttle is void: the
// probe must run instead of waiting it out.
func TestClaudeScopeDenialClearsUsageEndpointThrottle(t *testing.T) {
	transport := &supplementalProbeCounter{usageThrottle: true, probePrimary: true}
	ref := claudeCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := probeAccount()

	if _, _, _, throttled, err := ref.FetchUsageWindowsCachedWithObservation(context.Background(), client, account); err == nil || throttled {
		// The first throttled fetch reports the error itself; the flag is set
		// for the fetches that follow while the retry window is open.
		t.Fatalf("first fetch err=%v throttled=%v; want the throttle error", err, throttled)
	}
	if _, _, _, throttled, _ := ref.FetchUsageWindowsCachedWithObservation(context.Background(), client, account); !throttled {
		t.Fatal("usage endpoint throttle was not recorded")
	}

	ref.rememberClaudeUsageScopeDenied(account)
	windows, fresh, _, throttled, err := ref.FetchUsageWindowsCachedWithObservation(context.Background(), client, account)
	if err != nil || !fresh || throttled {
		t.Fatalf("after scope denial fresh=%v throttled=%v err=%v; want a fresh unthrottled probe result", fresh, throttled, err)
	}
	if transport.usageCalls != 1 || transport.probeCalls != 1 {
		t.Fatalf("usage=%d probe=%d; want the single throttled usage call and one probe", transport.usageCalls, transport.probeCalls)
	}
	if len(windows) == 0 {
		t.Fatal("probe windows missing")
	}
}

func TestClaudeStaleScopeDenialDoesNotClearNewCredentialThrottle(t *testing.T) {
	ref := &AccountRef{}
	old := probeAccount()
	current := old
	current.Token = "new-oauth-token"
	current.CredentialVersion = "new-refresh-chain"
	cacheKey := current.ID + "\x00" + string(current.Provider)
	ref.usageWindowsFailures = map[string]usageWindowsFailure{
		usageWindowsFailureKey(cacheKey): {
			err: errors.New("429 Too Many Requests"), retryAt: time.Now().Add(time.Hour),
			credentialKey: usageWindowsCredentialKey(current),
		},
	}

	// A late scope-denial result from the replaced credential must not remove
	// the newer login's account throttle.
	ref.rememberClaudeUsageScopeDenied(old)
	if _, ok := ref.usageWindowsFailures[usageWindowsFailureKey(cacheKey)]; !ok {
		t.Fatal("stale credential scope denial cleared the newer throttle")
	}
}

// The routing-score sweep has no credential details, only the account. A setup
// token's recorded scopes must still keep it off the usage endpoint there.
func TestClaudeSetupTokenNeverReachesUsageEndpoint(t *testing.T) {
	store := agentclaude.Store{Dir: t.TempDir()}
	const name = "setup@example.com"
	const token = "sk-ant-oat01-TESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOKENTESTTOK-FAKEFAKEAA"
	if err := store.ImportProfileCredential(name, agentclaude.SetupTokenCredential(token, time.Now())); err != nil {
		t.Fatal(err)
	}
	transport := &supplementalProbeCounter{usageScopeDenied: true, probePrimary: true}
	ref := claudeCollectionTestRef(t)
	ref.claudeStore = store
	client := &http.Client{Transport: transport}
	account := accounts.Account{
		ID: name, Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth,
		Token: token, Source: store.ClaudeConfigDir(name),
	}

	windows, fresh, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
	if err != nil || !fresh || len(windows) == 0 {
		t.Fatalf("fresh=%v err=%v windows=%+v", fresh, err, windows)
	}
	if transport.usageCalls != 0 || transport.probeCalls != 1 {
		t.Fatalf("usage=%d probe=%d; want no usage call and one probe", transport.usageCalls, transport.probeCalls)
	}
}

// The Messages probe comes back without limits on a transient overload. For a
// credential whose only usage source is that probe, the miss must not read as
// an authentication failure, which would zero the account's routing score and
// discard its last known usage.
func TestClaudeScopeDeniedEmptyProbeKeepsLastKnownUsage(t *testing.T) {
	transport := &supplementalProbeCounter{usageScopeDenied: true, probePrimary: true}
	ref := claudeCollectionTestRef(t)
	client := &http.Client{Transport: transport}
	account := probeAccount()

	if _, _, err := ref.FetchUsageWindowsCached(context.Background(), client, account); err != nil {
		t.Fatal(err)
	}
	advanceClaudeCollectionForTest(ref)
	expirePrimaryClaudeUsageForTest(t, ref, account)
	transport.probeEmpty = true

	windows, fresh, err := ref.FetchUsageWindowsCached(context.Background(), client, account)
	if err != nil {
		t.Fatalf("empty probe err=%v; want the last known usage", err)
	}
	if fresh || len(windows) == 0 {
		t.Fatalf("fresh=%v windows=%+v; want stale last known windows", fresh, windows)
	}

	// With nothing cached, the error must still not look like bad auth or a throttle.
	emptyTransport := &supplementalProbeCounter{usageScopeDenied: true, probeEmpty: true}
	unknown, unknownFresh, err := claudeCollectionTestRef(t).FetchUsageWindowsCached(context.Background(), &http.Client{Transport: emptyTransport}, account)
	if err == nil {
		t.Fatalf("expected an error with no usage source at all: windows=%+v fresh=%v usage=%d probe=%d", unknown, unknownFresh, emptyTransport.usageCalls, emptyTransport.probeCalls)
	}
	if authLikeUsageError(err.Error()) || usageWindowsIsThrottle(err) {
		t.Fatalf("error %q reads as an auth failure or a throttle", err)
	}
	if len(unknown) != 0 || unknownFresh || emptyTransport.usageCalls != 1 || emptyTransport.probeCalls != 1 {
		t.Fatalf("unknown quota fabricated evidence: windows=%+v fresh=%v usage=%d probe=%d", unknown, unknownFresh, emptyTransport.usageCalls, emptyTransport.probeCalls)
	}
}
func TestClaudeProbePrimaryHeadersDoNotOverrideUsageEndpoint(t *testing.T) {
	transport := &supplementalProbeCounter{includeSupplemental: true, probeRejectsPrimary: true, primaryUsed: 0}
	ref := claudeCollectionTestRef(t)
	client := &http.Client{Transport: transport}

	windows, _, err := ref.FetchUsageWindowsCached(context.Background(), client, probeAccount())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if transport.probeCalls != 1 {
		t.Fatalf("probe calls=%d; want 1", transport.probeCalls)
	}
	for _, window := range windows {
		switch window.Name {
		case "5h":
			if window.UsedPercent != 0 {
				t.Fatalf("probe overrode usage endpoint 5h: %+v", window)
			}
		case "7d":
			if window.UsedPercent != 12 {
				t.Fatalf("probe overrode usage endpoint 7d: %+v", window)
			}
		}
	}
	if window, cooked := accounts.WeeklyCookedWindow(windows); cooked {
		t.Fatalf("account cooked from probe headers: %+v", window)
	}
	if _, ok := fableUsageWindow(windows); !ok {
		t.Fatal("Fable window from the probe was dropped")
	}
}
