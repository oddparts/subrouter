package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
	"oddparts.dev/subrouter/selectacct"
)

func TestV2UsageInventoryAndQuota(t *testing.T) {
	now := time.Now().UTC()
	key := "private@example.com"
	item := func(provider accounts.Provider) accounts.AccountWithPolicy {
		return accounts.AccountWithPolicy{
			Account: accounts.Account{ID: key, Provider: provider, Label: "Private label", Token: "test-key"},
			Policy:  accounts.AccountPolicy{Enabled: true},
		}
	}
	codex, claude, kimi, qwen := item(accounts.ProviderCodex), item(accounts.ProviderClaude), item(accounts.ProviderKimi), item(accounts.ProviderQwenToken)
	codex.Policy.EndsAt = now
	claude.Account.AuthMode = accounts.AuthModeOAuth
	kimi.Account.AuthMode = accounts.AuthModeAPIKey
	qwen.Account.AuthMode = accounts.AuthModeAPIKey
	row := func(item accounts.AccountWithPolicy) AccountUsageStatus {
		return AccountUsageStatus{AccountStatus: AccountStatus{ID: key, Provider: item.Account.Provider, AuthMode: item.Account.AuthMode}}
	}
	codexRow := row(codex)
	codexRow.Windows = []accounts.UsageWindow{{Name: "weekly", UsedPercent: 100}}
	claudeRow := row(claude)
	claudeRow.RevokedKind = "org_oauth_disallowed"
	claudeRow.RevokedSince = now.Add(-time.Minute)
	kimiRow := row(kimi)
	kimiRow.ProviderHealth = "bad key"
	qwenRow := row(qwen)
	qwenRow.QuotaStatus = "login needed"
	qwenRow.UsageFetchedAt, qwenRow.UsageFresh = now.Add(-time.Minute), true
	quantityUsed, quantityLimit := 14.0, 20.0
	qwenRow.Windows = []accounts.UsageWindow{
		{Name: "weekly", UsedPercent: 0, ResetAt: now.Add(time.Hour), LimitWindowSeconds: 604800},
		{Name: "preview", Feature: "qwen4.0-max-preview", UsedPercent: 70, Used: &quantityUsed, Limit: &quantityLimit},
		{Name: "other", Feature: "qwen4-max", UsedPercent: 25},
	}
	ref := &AccountRef{usageStatusCache: []AccountUsageStatus{codexRow, claudeRow, kimiRow, qwenRow}}
	ref.credFail = map[string]credFailure{credFailureKey(qwen.Account): {err: "unauthorized_client", at: now}}
	s := Server{AccountRef: ref, v2IDs: newV2Identities("")}
	m := piModel{ID: "qwen4-max-preview", Aliases: []string{"qwen4.0-max-preview"}, observedAt: now.Add(-time.Second), allowed: piEligibility{
		selectacct.ScoreKey(accounts.ProviderQwenToken, key): {},
	}}
	got, err := s.piUsage([]accounts.AccountWithPolicy{codex, claude, kimi, qwen}, []piModel{m}, now)
	if err != nil {
		t.Fatal(err)
	}
	states := []string{"disabled_by_user", "disabled_by_provider", "login_required", "serving"}
	seen := make(map[string]bool)
	for i, account := range got {
		if account.State != states[i] {
			t.Errorf("%s state = %q, want %q", account.Pool, account.State, states[i])
		}
		if seen[account.ID] || !publicAccountPattern.MatchString(account.ID) {
			t.Errorf("%s received invalid or reused public ID", account.Pool)
		}
		seen[account.ID] = true
	}
	qwenUsage := got[3]
	if qwenUsage.ModelsAsOf == nil || !qwenUsage.ModelsAsOf.Equal(m.observedAt) || len(qwenUsage.Models) != 1 || qwenUsage.Models[0] != m.ID {
		t.Fatal("model support did not retain its observation time")
	}
	w := qwenUsage.Windows[0]
	if w.Used == nil || *w.Used != 0 || w.Limit == nil || *w.Limit != 100 || w.Unit != "percentage_point" {
		t.Fatal("measured zero quota utilization was lost")
	}
	w = qwenUsage.Windows[1]
	if w.Unit != "provider_quantity" || w.Used == nil || *w.Used != quantityUsed || w.Remaining != nil || w.Seconds != nil {
		t.Fatal("provider quantities or unknown fields were changed")
	}
	quota := m.quota(got)
	if len(quota) != 2 || quota[0].AccountID != qwenUsage.ID || quota[0].WindowID != "weekly" || quota[1].Remaining == nil || *quota[1].Remaining != 30 {
		t.Fatalf("invalid account-wide and model-specific quota: %+v", quota)
	}
	ref.credFail[credFailureKey(qwen.Account)] = credFailure{err: "invalid_grant", at: now}
	if got := s.piAccountState(qwen, qwenRow, now); got != "login_required" {
		t.Errorf("rejected refresh grant state = %q, want login_required", got)
	}
}

func TestV2UsageWireFields(t *testing.T) {
	var modelLists atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/kimi/v1/models": func(w http.ResponseWriter, r *http.Request) {
			modelLists.Add(1)
			jsonHandler(`{"data":[{"id":"k3"}]}`)(w, r)
		},
	})
	a := accounts.Account{ID: "private@example.com", Email: "private@example.com", Label: "Private label", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey, Token: "test-key"}
	h := Server{Accounts: []accounts.Account{a}, KimiUpstream: up.url(t, "/kimi"), Sessions: newSessionStore(t), MaxBodyBytes: 1 << 20}.Handler()
	w := piRequest(h, "usage?snapshot=1", "")
	if w.Code != http.StatusOK {
		t.Fatalf("usage status %d: %s", w.Code, w.Body.String())
	}
	var doc struct {
		AsOf     time.Time                    `json:"as_of"`
		Partial  bool                         `json:"partial"`
		Accounts []map[string]json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || doc.AsOf.IsZero() || !doc.Partial || len(doc.Accounts) != 1 {
		t.Fatalf("invalid usage snapshot: %s", w.Body.String())
	}
	got := doc.Accounts[0]
	for field, want := range map[string]string{"plan": "null", "windows": "[]", "state": `"serving"`} {
		if string(got[field]) != want {
			t.Errorf("%s = %s, want %s", field, got[field], want)
		}
	}
	if str := w.Body.String(); strings.Contains(str, a.Email) || strings.Contains(str, a.Label) {
		t.Error("usage disclosed personal account data")
	}
	if modelLists.Load() != 0 {
		t.Fatal("snapshot read triggered upstream model discovery")
	}
	checkUsage := func() {
		t.Helper()
		w := piRequest(h, "usage", "")
		var usage struct{ Accounts []piAccount }
		if err := json.Unmarshal(w.Body.Bytes(), &usage); err != nil || w.Code != http.StatusOK ||
			len(usage.Accounts) != 1 || len(usage.Accounts[0].Models) != 1 || usage.Accounts[0].Models[0] != "k3" ||
			usage.Accounts[0].ModelsAsOf == nil || modelLists.Load() != 1 {
			t.Fatalf("usage did not expose the account model: status %d, lists %d, err %v", w.Code, modelLists.Load(), err)
		}
	}
	checkUsage()
	var catalog struct {
		Data []piModel `json:"data"`
	}
	w = piRequest(h, "models", "")
	if err := json.Unmarshal(w.Body.Bytes(), &catalog); err != nil || w.Code != http.StatusOK ||
		modelLists.Load() != 1 || len(catalog.Data) != 1 || catalog.Data[0].ID != "k3" {
		t.Fatalf("unexpected catalog: status %d, lists %d", w.Code, modelLists.Load())
	}
	checkUsage()
}

func TestV2UsageRecentHistorySurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(dir, "empty-codex"))
	a := accounts.Account{ID: "history", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "test-key"}
	first := &AccountRef{accounts: []accounts.Account{a}, store: accounts.CodexStore{Dir: dir}, claudeStore: agentclaude.Store{Dir: dir}}
	now := time.Now().UTC().Truncate(time.Second)
	earlierReset, nextReset := now.Add(-30*time.Second), now.Add(time.Hour)
	row := AccountUsageStatus{AccountStatus: AccountStatus{ID: a.ID, Provider: a.Provider}, PlanType: "pro"}
	for i, observed := range []time.Time{now.Add(-61 * time.Minute), now.Add(-time.Minute), now} {
		used, reset := []float64{70, 95, 2}[i], earlierReset
		if i == 2 {
			reset = nextReset
		}
		row.UsageFetchedAt = observed
		row.Windows = []accounts.UsageWindow{{Name: "weekly", UsedPercent: used, ResetAt: reset}}
		first.recordPiUsage([]AccountUsageStatus{row})
	}
	first.recordPiUsage([]AccountUsageStatus{row})
	first.persistUsageStatusSnapshot([]AccountUsageStatus{row})
	second := &AccountRef{accounts: first.accounts, store: first.store, claudeStore: first.claudeStore}
	second.restoreUsageStatusSnapshot()
	s := Server{AccountRef: second, v2IDs: newV2Identities("")}
	got, err := s.piUsage(decorateAccountsWithDefaultPolicy([]accounts.Account{a}), nil, now)
	if err != nil || len(got) != 1 || len(got[0].Windows) != 1 {
		t.Fatalf("restored usage = %v, error = %v", got, err)
	}
	w := got[0].Windows[0]
	if !piUsagePartial(got) || !w.ObservedAt.Equal(now) || len(w.Readings) != 2 ||
		*w.Readings[0].Used != 95 || !w.Readings[0].ResetAt.Equal(earlierReset) ||
		*w.Readings[1].Used != 2 || !w.Readings[1].ResetAt.Equal(nextReset) {
		t.Fatal("restored history lost its sampling or reset boundaries")
	}
	oldWindow := piWindowKey{a.Provider, a.ID, "weekly"}
	siblingWindow := piWindowKey{accounts.ProviderKimi, a.ID, "weekly"}
	second.piHistory[siblingWindow] = second.piHistory[oldWindow]
	oldEpoch := second.usageStatusEpoch
	second.invalidateReplacedAccountUsage([]accounts.Account{a}, nil)
	second.mergeUsageStatusesLocked([]AccountUsageStatus{row}, oldEpoch)
	if len(second.piHistory[siblingWindow]) != 2 || len(second.piHistory[oldWindow]) != 0 {
		t.Fatal("account removal failed to preserve unrelated history or fence a late observation")
	}
}

func TestV2PrepaidBalanceWithoutQuotaWindow(t *testing.T) {
	balance := 365.0
	a := accounts.Account{ID: "a", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth}
	s := Server{
		Accounts: []accounts.Account{a},
		v2IDs:    newV2Identities(""),
		AccountRef: &AccountRef{usageStatusCache: []AccountUsageStatus{{
			AccountStatus: AccountStatus{ID: a.ID, Provider: a.Provider},
			ExtraUsage:    &accounts.ExtraUsageInfo{CreditsBalance: &balance},
		}}},
	}
	rows, err := s.piUsage(decorateAccountsWithDefaultPolicy(s.Accounts), nil, time.Now())
	if err != nil || len(rows) != 1 || rows[0].PrepaidBalanceCents == nil || *rows[0].PrepaidBalanceCents != 365 || len(rows[0].Windows) != 0 {
		t.Fatal("prepaid balance lost or synthesized a quota")
	}
}

func TestV2UsageProjectsSubscriptionMetadata(t *testing.T) {
	a := accounts.Account{ID: "subscription", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture-token", AccountID: "workspace"}
	observed := time.Now().UTC().Truncate(time.Second)
	renews := time.Date(2027, 1, 20, 12, 0, 0, 0, time.UTC)
	info := &accounts.SubscriptionInfo{Source: "accounts_check", ObservedAt: observed, RenewsAt: renews, BillingPeriod: "monthly", Currency: "USD"}
	meta := &accounts.ObservationMeta{State: accounts.ObservationFresh, Source: "accounts_check", ObservedAt: observed}
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	record := usageCollectionRecord{
		CredentialKey: collectionCredentialKey(a, "subscription"), Meta: *meta,
		Status: &AccountUsageStatus{Subscription: info},
	}
	path := usageCollectionPath(store, a, "subscription")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return nil, errors.New("unexpected provider request")
	})}
	ref := NewAccountRef(store, []accounts.Account{a}, client)
	ref.collectionNow = func() time.Time { return observed }
	s := Server{
		Accounts: []accounts.Account{a}, v2IDs: newV2Identities(""),
		AccountRef: ref,
	}
	rows, err := s.piUsage(decorateAccountsWithDefaultPolicy(s.Accounts), nil, time.Now())
	if err != nil || len(rows) != 1 || rows[0].Subscription == nil || !rows[0].Subscription.RenewsAt.Equal(renews) || rows[0].SubscriptionObservation == nil || rows[0].SubscriptionObservation.State != accounts.ObservationFresh || requests.Load() != 0 {
		t.Fatalf("subscription projection = %+v, error = %v", rows, err)
	}
	wire, err := json.Marshal(rows[0])
	if err != nil || !strings.Contains(string(wire), `"subscription"`) || !strings.Contains(string(wire), `"subscription_observation"`) {
		t.Fatalf("subscription JSON = %s, error = %v", wire, err)
	}
}

func TestV2UsageAndCatalogShareCompleteSweep(t *testing.T) {
	for _, first := range []string{"models", "usage"} {
		t.Run(first, func(t *testing.T) {
			a := accounts.Account{ID: "kimi-code", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth, Token: "fixture"}
			source := &stubOAuthUsageSource{
				stubOAuthSource: stubOAuthSource{provider: a.Provider, listed: []accounts.Account{a}, refreshed: a},
				windows: []accounts.UsageWindow{
					{Name: "5h", UsedPercent: 25, LimitWindowSeconds: 18000},
					{Name: "7d", UsedPercent: 80, LimitWindowSeconds: 604800},
				},
			}
			ref := &AccountRef{
				accounts: []accounts.Account{a}, store: accounts.CodexStore{Dir: t.TempDir()}, claudeStore: agentclaude.Store{Dir: t.TempDir()},
				client: http.DefaultClient, oauthSources: []OAuthAccountSource{source},
			}
			ref.usageStatusCache = ref.pendingUsageStatuses()
			ref.usageStatusAt = time.Now()
			up := newCCFakeUpstream(t, map[string]http.HandlerFunc{"/kimi/v1/models": jsonHandler(`{"data":[{"id":"k3"}]}`)})
			h := Server{AccountRef: ref, KimiUpstream: up.url(t, "/kimi"), Sessions: newSessionStore(t)}.Handler()
			if w := piRequest(h, "usage?snapshot=1", ""); w.Code != 200 || source.refreshCalls != 0 {
				t.Fatal("snapshot must stay passive")
			}
			var swept time.Time
			for _, path := range []string{first, "usage", "models"} {
				w := piRequest(h, path, "")
				var doc struct {
					Data     []piModel
					Accounts []piAccount
				}
				if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || w.Code != 200 {
					t.Fatalf("%s status %d: %v", path, w.Code, err)
				}
				ref.usageStatusMu.Lock()
				at := ref.usageSweepAt
				ref.usageStatusMu.Unlock()
				if at.IsZero() || !swept.IsZero() && !at.Equal(swept) {
					t.Fatal("expected one complete sweep for both resources")
				}
				swept = at
				if path == "usage" {
					if len(doc.Accounts) != 1 || len(doc.Accounts[0].Windows) != 2 {
						t.Fatal("missing account windows")
					}
				} else if len(doc.Data) != 1 || len(doc.Data[0].Quota) != 2 || doc.Data[0].Quota[0].Remaining == nil || *doc.Data[0].Quota[0].Remaining != 75 {
					t.Fatal("missing model quota")
				}
			}
		})
	}
}
