package proxy

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

func TestQwenRetryQuotaEvidenceResolvesMembershipFromCurrentCredential(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	account := accounts.Account{ID: "qwen-subscription:member", Provider: accounts.ProviderQwenOAuth, AuthMode: accounts.AuthModeOAuth, AccountID: "membership", Token: "access", CredentialVersion: "grant"}
	ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{account}, nil)
	scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	server := Server{AccountRef: ref, SchedulerRef: scheduler}
	server.accountListSnapshotContext(t.Context())
	reset := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	body := []byte(fmt.Sprintf(`{"error":{"code":"insufficient_quota","quota":{"reset_at":%d}}}`, reset.Unix()))
	// Active failover reports the addressed credential identity; the authoritative
	// account snapshot owns its stable membership subject.
	server.markAccountExhaustedFromResponseBodyForAccount(accounts.Account{ID: account.ID, Provider: account.Provider, CredentialVersion: account.CredentialIdentity()}, "", 402, nil, body)
	rotated := account
	rotated.Token, rotated.CredentialVersion = "rotated-access", "rotated-grant"
	ref.replace(rotated)
	loaded, generation, revision := ref.CredentialSnapshot()
	scheduler.SyncAccountCredentials(generation, revision, SchedulerAccounts(loaded))
	if until, held := scheduler.ExhaustedUntilFor(account.Provider, account.ID, ""); !held || !until.Equal(reset) {
		t.Fatal("active failover lost the membership quota hold after ordinary OAuth rotation", held, until)
	}
}

func TestQwenTokenLateRefusalsKeepMonthlyDeadline(t *testing.T) {
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	key := accounts.Account{ID: "qwen-token:plan", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "key"}
	body := []byte(`{"error":{"code":"insufficient_quota","message":"Your token-plan 1-month quota has been exhausted."}}`)
	reset := time.Now().Add(4 * 24 * time.Hour).UTC().Truncate(time.Second)
	for _, managed := range []bool{false, true} {
		t.Run(fmt.Sprintf("managed=%v", managed), func(t *testing.T) {
			scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
			server := Server{Accounts: []accounts.Account{key}, SchedulerRef: scheduler}
			if managed {
				server.AccountRef = NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, server.Accounts, nil)
				server.Accounts = nil
				server.accountListSnapshotContext(t.Context())
			}
			header := http.Header{"Retry-After": {reset.Format(http.TimeFormat)}}
			server.markAccountExhaustedFromResponseBodyForAccount(key, "", http.StatusTooManyRequests, header, body)
			server.markAccountExhaustedFromResponseBodyForAccount(key, "", http.StatusTooManyRequests, nil, body)
			if until, held := scheduler.ExhaustedUntilFor(key.Provider, key.ID, ""); !held || !until.Equal(reset) {
				t.Errorf("deadline after a 429 without Retry-After = %v, want %v", until, reset)
			}
			server.markAccountExhaustedCredentialForAccount(key)
			if until, held := scheduler.ExhaustedUntilFor(key.Provider, key.ID, ""); !held || !until.Equal(reset) {
				t.Errorf("deadline after a 401 = %v, want %v", until, reset)
			}
		})
	}
}

func TestQwenTokenMonthlyDeadlineTakesPrecedenceOverEstimate(t *testing.T) {
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	key := accounts.Account{ID: "qwen-token:plan", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "key"}
	body := []byte(`{"error":{"code":"insufficient_quota","message":"Your token-plan 1-month quota has been exhausted."}}`)
	now := time.Now()
	reset := now.Add(5 * time.Minute).UTC().Truncate(time.Second)
	hint := http.Header{"Retry-After": {reset.Format(http.TimeFormat)}}
	for _, tc := range []struct {
		name          string
		first, second http.Header
	}{
		{"estimate first", nil, hint},
		{"provider first", hint, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := NewAccountRef(accounts.CodexStore{Dir: t.TempDir()}, []accounts.Account{key}, nil)
			scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
			server := Server{AccountRef: ref, SchedulerRef: scheduler}
			server.accountListSnapshotContext(t.Context())

			server.markAccountExhaustedFromResponseBodyForAccount(key, "", http.StatusTooManyRequests, tc.first, body)
			server.markAccountExhaustedFromResponseBodyForAccount(key, "", http.StatusTooManyRequests, tc.second, body)
			if until, held := scheduler.ExhaustedUntilFor(key.Provider, key.ID, ""); !held || !until.Equal(reset) {
				t.Errorf("monthly hold ends at %v, want %v", until, reset)
			}

			server.markAccountExhaustedCredentialForAccount(key)
			if until, held := scheduler.ExhaustedUntilFor(key.Provider, key.ID, ""); !held || until.Before(now.Add(time.Hour)) || until.After(time.Now().Add(time.Hour)) {
				t.Errorf("independent auth hold ends at %v, want one hour after the 401", until)
			}

			if _, held := scheduler.ExplicitBlockedUntilFor(key.Provider, key.ID, "", now.Add(2*time.Hour)); held {
				t.Error("expired monthly and auth holds still block the credential")
			}
			if _, held := scheduler.ExhaustedUntilFor(key.Provider, key.ID, ""); held {
				t.Error("expired monthly or auth hold was retained")
			}

			server.markAccountExhaustedFromResponseBodyForAccount(key, "", http.StatusTooManyRequests, hint, body)
			replacement := key
			replacement.Token = "replacement"
			ref.replace(replacement)
			server.accountListSnapshotContext(t.Context())
			server.markAccountExhaustedFromResponseBodyForAccount(key, "", http.StatusTooManyRequests, hint, body)
			if _, held := scheduler.ExplicitBlockedUntilFor(key.Provider, key.ID, "", now); held {
				t.Error("replaced or late credential held the new key out of routing")
			}
		})
	}
}
