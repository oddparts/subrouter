package selectacct

import (
	"fmt"
	"testing"
	"time"

	"oddparts.dev/subrouter/account"
)

// A key held out for spent credits must rank behind exhausted subscriptions:
// the Claude proxy reaches paid extra usage only from an exhausted
// subscription pick, so a dead key ahead of them would shadow that tier.
func TestPickRanksExhaustedAPIKeyBehindExhaustedSubscription(t *testing.T) {
	ref := NewSchedulerRef(NewScheduler([]Score{
		{AccountID: "plan", Provider: account.ProviderClaude, Headroom: 0, ShortHeadroom: 0},
		{AccountID: "claude:spent", Provider: account.ProviderClaude, Headroom: 0.01, ShortHeadroom: 0.01, MissingModelSupport: ModelSupportUnknown},
	}))
	candidates := []account.Account{
		{ID: "claude:spent", Provider: account.ProviderClaude, AuthMode: account.AuthModeAPIKey},
		{ID: "plan", Provider: account.ProviderClaude, AuthMode: account.AuthModeOAuth},
	}
	got, err := ref.Get().Pick(candidates)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "claude:spent" {
		t.Fatalf("got %q, want the unspent key ahead of an exhausted subscription", got.ID)
	}

	ref.MarkCreditExhaustedUntil(account.ProviderClaude, "claude:spent", time.Now().Add(time.Hour))
	scheduler := ref.Get()
	if tier := scheduler.SelectionTier(candidates[0]); tier != SelectionTierExhaustedAPIKey {
		t.Fatalf("spent key tier = %d, want %d", tier, SelectionTierExhaustedAPIKey)
	}
	got, err = scheduler.Pick(candidates)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "plan" {
		t.Fatalf("got %q, want the exhausted subscription ahead of the spent key", got.ID)
	}
	if _, held := ref.CreditExhaustedUntil(account.ProviderClaude, "claude:spent", time.Now()); !held {
		t.Fatal("credit hold not reported")
	}
	if _, held := ref.CreditExhaustedUntil(account.ProviderClaude, "claude:spent", time.Now().Add(2*time.Hour)); held {
		t.Fatal("credit hold reported after its expiry")
	}
}

// An API key has no subscription model pools. Declaring missing buckets
// unknown keeps it routable for Opus/Sonnet requests instead of scoring it
// zero (and therefore exhausted) in every pool another account reports.
func TestAPIKeyWithUnknownModelSupportStaysRoutableInModelPool(t *testing.T) {
	scheduler := NewScheduler([]Score{
		{AccountID: "plan", Provider: account.ProviderClaude, Headroom: 0.9, ShortHeadroom: 0.9,
			ModelScores: map[string]Score{"opus": {AccountID: "plan", Provider: account.ProviderClaude, Headroom: 0, ShortHeadroom: 0}}},
		{AccountID: "claude:key", Provider: account.ProviderClaude, Headroom: 0.01, ShortHeadroom: 0.01, MissingModelSupport: ModelSupportUnknown},
	}).ForModel("opus")
	key := account.Account{ID: "claude:key", Provider: account.ProviderClaude, AuthMode: account.AuthModeAPIKey}
	if scheduler.Exhausted(account.ProviderClaude, key.ID) {
		t.Fatal("API key scored exhausted in a model pool it has no bucket for")
	}
	got, err := scheduler.Pick([]account.Account{
		{ID: "plan", Provider: account.ProviderClaude, AuthMode: account.AuthModeOAuth},
		key,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != key.ID {
		t.Fatalf("got %q, want the API key while the plan's opus pool is exhausted", got.ID)
	}
}

func TestCreditHoldUsesCurrentCredentialSnapshot(t *testing.T) {
	now := time.Now()
	ref := NewSchedulerRef(NewScheduler(nil))
	old := account.Account{ID: "claude:key", Provider: account.ProviderClaude, AuthMode: account.AuthModeAPIKey, Token: "old"}
	if !ref.MarkCreditExhaustedForSnapshot(old.Provider, old.ID, old.CredentialIdentity(), now.Add(time.Hour), 1, 1, []account.Account{old}) {
		t.Fatal("current refusal rejected")
	}
	if !ref.Get().Exhausted(old.Provider, old.ID) {
		t.Fatal("credit hold did not affect routing")
	}
	replacement := old
	replacement.Token = "new"
	ref.AdvanceAccountGenerationWithAccounts(1, 2, []account.Account{replacement})
	if _, held := ref.CreditExhaustedUntil(old.Provider, old.ID, now); held || ref.Get().Exhausted(old.Provider, old.ID) {
		t.Fatal("replacement inherited old credit refusal")
	}
	if ref.MarkCreditExhaustedForSnapshot(old.Provider, old.ID, old.CredentialIdentity(), now.Add(2*time.Hour), 1, 1, []account.Account{old}) {
		t.Fatal("late old snapshot published")
	}
	until := now.Add(time.Hour)
	if !ref.MarkCreditExhaustedForSnapshot(replacement.Provider, replacement.ID, replacement.CredentialIdentity(), until, 1, 2, []account.Account{replacement}) {
		t.Fatal("replacement refusal rejected")
	}
	ref.MarkCreditExhaustedForSnapshot(replacement.Provider, replacement.ID, replacement.CredentialIdentity(), now.Add(time.Minute), 1, 2, []account.Account{replacement})
	if got, _ := ref.CreditExhaustedUntil(old.Provider, old.ID, now); !got.Equal(until) {
		t.Fatal("shorter observation truncated newer hold")
	}
	ref.MarkCreditExhaustedUntil(old.Provider, old.ID, now.Add(-time.Second))
	if _, held := ref.CreditExhaustedUntil(old.Provider, old.ID, now); held {
		t.Fatal("explicit credit update did not release hold")
	}
}

func TestExpiredVersionedCreditHoldsArePrunedWithoutOtherExpiries(t *testing.T) {
	ref := NewSchedulerRef(NewScheduler(nil))
	var pool []account.Account
	for i := 0; i < 100; i++ {
		pool = append(pool, account.Account{ID: fmt.Sprint("apikey:", i), Provider: account.ProviderCodex, AuthMode: account.AuthModeAPIKey, Token: fmt.Sprint("key-", i)})
	}
	for _, entry := range pool {
		if !ref.MarkCreditExhaustedForSnapshot(entry.Provider, entry.ID, entry.CredentialIdentity(), time.Now().Add(-time.Second), 1, 1, pool) {
			t.Fatal("valid snapshot rejected")
		}
	}
	if len(ref.creditExhaustedUntil) != 100 {
		t.Fatalf("hold count=%d", len(ref.creditExhaustedUntil))
	}
	ref.Get()
	if len(ref.creditExhaustedUntil) != 0 {
		t.Fatalf("expired versioned credit holds retained=%d", len(ref.creditExhaustedUntil))
	}
}
