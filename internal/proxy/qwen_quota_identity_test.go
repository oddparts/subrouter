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
