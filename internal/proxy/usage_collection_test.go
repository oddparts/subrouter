package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestUsageCollectionDecisionHonorsAttemptFloor(t *testing.T) {
	now := time.Now()
	record := usageCollectionRecord{Meta: accounts.ObservationMeta{ObservedAt: now.Add(-time.Hour), NextAttemptAt: now.Add(time.Minute)}}
	if decideUsageCollection(now, record) {
		t.Fatal("stale value bypassed attempt floor")
	}
	if !decideUsageCollection(now.Add(time.Minute), record) {
		t.Fatal("permitted collection remained blocked")
	}
}

func TestUsageCollectionBudgetIsSharedAcrossWorkersAndRestart(t *testing.T) {
	now := time.Now()
	clock := now
	account := accounts.Account{ID: "fixture", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "first"}
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	first := NewAccountRef(store, []accounts.Account{account}, nil)
	first.collectionNow = func() time.Time { return clock }
	claim, err := first.claimUsageCollection(account)
	if err != nil {
		t.Fatal(err)
	}
	second := NewAccountRef(store, []accounts.Account{account}, nil)
	second.collectionNow = first.collectionNow
	if _, err := second.claimUsageCollection(account); err == nil {
		t.Fatal("overlapping worker ignored first attempt")
	}
	clock = now.Add(11 * time.Minute)
	claim, err = second.claimUsageCollection(account)
	if err != nil {
		t.Fatal(err)
	}
	meta := second.completeUsageCollection(claim, account, []accounts.UsageWindow{{Name: "7d", UsedPercent: 24}}, errors.New("provider unavailable"))
	if !meta.NextAttemptAt.After(clock) {
		t.Fatal("failure has no negative cache")
	}
	third := NewAccountRef(store, []accounts.Account{account}, nil)
	third.collectionNow = first.collectionNow
	rotated := account
	rotated.Token = "ordinary-rotation"
	if _, err := third.claimUsageCollection(rotated); err == nil {
		t.Fatal("rotation or restart bypassed shared attempt floor")
	}
}

func TestUsageCollectionClaimConcurrentReaders(t *testing.T) {
	account := accounts.Account{ID: "fixture", Provider: accounts.ProviderClaude}
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	var winners atomic.Int32
	var group sync.WaitGroup
	start := make(chan struct{})
	for range 16 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			ref := NewAccountRef(store, nil, nil)
			if _, err := ref.claimUsageCollection(account); err == nil {
				winners.Add(1)
			}
		}()
	}
	close(start)
	group.Wait()
	if winners.Load() != 1 {
		t.Fatalf("claims=%d, want1", winners.Load())
	}
}

func TestUsageCollectionClaimAcrossProcesses(t *testing.T) {
	if dir := os.Getenv("SUBROUTER_TEST_USAGE_CLAIM_DIR"); dir != "" {
		ref := NewAccountRef(accounts.CodexStore{Dir: filepath.Join(dir, "accounts")}, nil, nil)
		_, err := ref.claimUsageCollection(accounts.Account{ID: "fixture", Provider: accounts.ProviderClaude})
		if err != nil {
			os.Exit(3)
		}
		os.Exit(0)
	}
	dir := t.TempDir()
	var winners int
	for range 2 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestUsageCollectionClaimAcrossProcesses$")
		cmd.Env = append(os.Environ(), "SUBROUTER_TEST_USAGE_CLAIM_DIR="+dir)
		err := cmd.Run()
		if err == nil {
			winners++
		} else {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 3 {
				t.Fatal(err)
			}
		}
	}
	if winners != 1 {
		t.Fatalf("process claims=%d", winners)
	}
}

func TestUsageCollectionScopeIsTenantLocal(t *testing.T) {
	account := accounts.Account{ID: "same-label", Provider: accounts.ProviderClaude}
	for _, tenant := range []string{"a", "b"} {
		ref := NewAccountRef(accounts.CodexStore{Dir: filepath.Join(t.TempDir(), tenant, "accounts")}, nil, nil)
		if _, err := ref.claimUsageCollection(account); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUsageCollectionRenameKeepsStableClaudeProfileDeadline(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}
	account := accounts.Account{ID: "before@example.test", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fixture", Source: filepath.Join(store.StoreDir(), "claude", "stable-profile")}
	ref := NewAccountRef(store, []accounts.Account{account}, nil)
	if _, err := ref.claimUsageCollection(account); err != nil {
		t.Fatal(err)
	}
	renamed := account
	renamed.ID = "after@example.test"
	if _, err := ref.claimUsageCollection(renamed); err == nil {
		t.Fatal("registry rename reset the same credential directory's collection budget")
	}
}

func TestUsageCollectionNeverWritesWithoutStateOwner(t *testing.T) {
	if _, err := (&AccountRef{}).claimUsageCollection(accounts.Account{ID: "fixture", Provider: accounts.ProviderClaude}); err == nil {
		t.Fatal("missing owner permitted optional provider collection")
	}
}

func TestUsageCollectionRecordPreservesProviderDeadline(t *testing.T) {
	now := time.Now()
	record := usageCollectionRecord{Meta: accounts.ObservationMeta{State: accounts.ObservationCooldown, AttemptedAt: now, NextAttemptAt: now.Add(time.Hour), RetrySource: "provider_header"}}
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var restored usageCollectionRecord
	if err := json.Unmarshal(body, &restored); err != nil {
		t.Fatal(err)
	}
	if decideUsageCollection(now.Add(30*time.Minute), restored) {
		t.Fatal("restart shortened provider deadline")
	}
}

func TestPassiveExhaustionExpeditesOnlyQuotaCollections(t *testing.T) {
	for _, resource := range []string{"usage", "messages_probe", "subscription"} {
		t.Run(resource, func(t *testing.T) {
			ref := usageCollectionTestRef(t)
			clock := time.Now()
			ref.collectionNow = func() time.Time { return clock }
			account := accounts.Account{ID: "reset@example.com", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth, Token: "fixture"}
			ref.accounts = []accounts.Account{account}
			claim, err := ref.claimUsageCollection(account, resource)
			if err != nil {
				t.Fatal(err)
			}
			ref.completeUsageCollection(claim, account, nil, nil)

			clock = clock.Add(time.Minute)
			header := passiveClaudeHeader("5h", "1")
			header.Set("Anthropic-Ratelimit-Unified-5h-Status", "rejected")
			if _, ok, _, _ := ref.observeClaudeQuotaHeaders(account, header, clock); !ok {
				t.Fatal("passive response did not record exhausted quota")
			}

			_, err = ref.claimUsageCollection(account, resource)
			var deferred *usageCollectionDeferred
			if resource == "subscription" {
				if !errors.As(err, &deferred) {
					t.Fatalf("optional collection was expedited: %v", err)
				}
			} else if err != nil {
				t.Fatalf("quota collection was not expedited: %v", err)
			}
		})
	}
}

func TestMessagesRetryAfterFencesReplacementClaims(t *testing.T) {
	for _, replace := range []bool{false, true} {
		name := "routine refresh"
		if replace {
			name = "replacement at the same clock time"
		}
		t.Run(name, func(t *testing.T) {
			ref := usageCollectionTestRef(t)
			now := time.Now().UTC()
			ref.collectionNow = func() time.Time { return now }
			original := probeAccount()
			current := original
			current.Token = "new-fixture"
			claim, err := ref.claimUsageCollection(original, "messages_probe")
			if err != nil {
				t.Fatal(err)
			}
			if replace {
				ref.clearUsageCollectionState(original)
				if _, err := ref.claimUsageCollection(current, "messages_probe"); err != nil {
					t.Fatal(err)
				}
			} else {
				ref.migrateUsageCredentialState(original, current)
			}

			read := func() usageCollectionRecord {
				t.Helper()
				var result usageCollectionRecord
				if err := withUsageCollectionRecord(claim.path, func(record *usageCollectionRecord) error {
					result = *record
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return result
			}
			want := read()
			claim.providerRetryAt = now.Add(time.Hour)
			ref.completeUsageCollection(claim, original, []accounts.UsageWindow{{Name: "7d", UsedPercent: 95}}, nil)
			if !replace {
				want.Meta.NextAttemptAt = claim.providerRetryAt.UTC()
				want.Meta.RetrySource = "provider_header"
				want.ProviderRetryAt = claim.providerRetryAt.UTC()
			}
			if got := read(); !reflect.DeepEqual(got, want) {
				t.Fatalf("deadline=%s source=%q, want %s %q with other observation fields preserved",
					got.Meta.NextAttemptAt, got.Meta.RetrySource, want.Meta.NextAttemptAt, want.Meta.RetrySource)
			}
		})
	}
}

func TestMessagesRetryAfterSurvivesRotationDuringAuthRetry(t *testing.T) {
	ref := usageCollectionTestRef(t)
	now := time.Now()
	ref.collectionNow = func() time.Time { return now }
	original := probeAccount()
	current := original
	current.Token = "rotated"

	claim, err := ref.claimUsageCollection(original, "messages_probe")
	if err != nil {
		t.Fatal(err)
	}
	failure := ref.completeUsageCollection(claim, original, nil, errors.New("401 Unauthorized"))
	now = failure.NextAttemptAt
	retry, err := ref.claimUsageCollection(original, "messages_probe")
	if err != nil {
		t.Fatal(err)
	}

	ref.migrateUsageCredentialState(original, current)
	now = now.Add(time.Second)
	var deferred *usageCollectionDeferred
	if _, err := ref.claimUsageCollection(current, "messages_probe"); !errors.As(err, &deferred) {
		t.Errorf("rotated credential bypassed the active Messages claim: %v", err)
	}
	retry.providerRetryAt = now.Add(time.Hour)
	ref.completeUsageCollection(retry, original, nil, nil)
	_, err = ref.claimUsageCollection(current, "messages_probe")
	if !errors.As(err, &deferred) || !deferred.meta.NextAttemptAt.Equal(retry.providerRetryAt) ||
		deferred.meta.RetrySource != "provider_header" || deferred.meta.Failure != nil {
		t.Fatalf("rotated credential did not inherit only the Messages Retry-After: %v", err)
	}
}

func TestRetiredCollectionNeverContactsProvider(t *testing.T) {
	ref := NewAccountRef(accounts.CodexStore{Dir: filepath.Join(t.TempDir(), "accounts")}, nil, nil)
	ref.optionalCollectionAllowed = func() bool { return false }
	_, _, _, err := ref.fetchClaudeUsageWithBudget(context.Background(), nil, accounts.Account{ID: "fixture", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth})
	if err == nil {
		t.Fatal("retired collector permitted I/O")
	}
}
