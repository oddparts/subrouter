package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
	"oddparts.dev/subrouter/session"
)

var errAccountRenameUnsupported = errors.New("rename supports a usable Claude subscription profile; re-authorize a revoked credential first")

type accountRenameHeldError struct{ until time.Time }

func (e *accountRenameHeldError) Error() string {
	if e.until.IsZero() {
		return "account has a serving restriction; clear it before renaming"
	}
	return "account has a serving hold; retry rename after " + e.until.UTC().Format(time.RFC3339)
}

func accountRenamePath(r *http.Request) (accounts.Provider, string, bool) {
	path, ok := strings.CutSuffix(r.URL.EscapedPath(), "/rename")
	if !ok {
		return "", "", false
	}
	return accountPolicyRoute(path)
}

func (s Server) handleAccountRename(w http.ResponseWriter, r *http.Request, provider accounts.Provider, from string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", 405)
		return
	}
	if provider != accounts.ProviderClaude {
		http.Error(w, "rename supports Claude subscription profiles", 422)
		return
	}
	var input struct {
		Name string `json:"name"`
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF || agentclaude.ValidateProfileNameAllowEmail(input.Name) != nil {
		http.Error(w, "invalid account rename", 400)
		return
	}
	if err := s.renameClaudeAccount(r.Context(), from, input.Name); err != nil {
		status := http.StatusInternalServerError
		var held *accountRenameHeldError
		switch {
		case errors.As(err, &held):
			status = http.StatusConflict
			if !held.until.IsZero() {
				w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(time.Until(held.until).Seconds())))))
			}
		case errors.Is(err, errAccountPolicyNotFound), errors.Is(err, agentclaude.ErrProfileRenameNotFound):
			status = 404
		case errors.Is(err, agentclaude.ErrProfileRenameConflict):
			status = 409
		case errors.Is(err, errAccountPolicyAmbiguous):
			status = 409
		case errors.Is(err, errAccountRenameUnsupported):
			status = 422
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			status = 408
		}
		http.Error(w, "rename account: "+err.Error(), status)
		return
	}
	writeJSON(w, map[string]any{"provider": provider, "id": input.Name, "previous_id": from})
}

func (s Server) renameClaudeAccount(ctx context.Context, from, to string) (err error) {
	return s.renameClaudeAccountWithRevision(ctx, from, to, "", "")
}

func (s Server) renameClaudeAccountWithRevision(ctx context.Context, from, to, publicID, expectedRevision string) (err error) {
	if s.AccountRef == nil || s.AccountRef.policyStore == nil {
		return errAccountPolicyNotFound
	}
	ref := s.AccountRef
	if err := lockMutexContext(ctx, &ref.installMu); err != nil {
		return err
	}
	defer ref.installMu.Unlock()
	transaction, err := lockAccountImportTransaction(ctx, ref.store.StoreDir())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, transaction.Close()) }()
	if _, err := reconcileCompletedAccountRollback(ctx, ref.store, advanceAccountDiskGeneration); err != nil {
		return err
	}
	loaded, _, err := ref.ReloadSnapshot()
	if err != nil {
		return err
	}
	account, err := exactAccountForProvider(loaded, accounts.ProviderClaude, from)
	if err != nil {
		return err
	}
	if account.AuthMode != accounts.AuthModeOAuth {
		return errAccountRenameUnsupported
	}
	if _, dead := claudeCredentialRevokedSince(ref.claudeCostStore(), account); dead {
		return errAccountRenameUnsupported
	}
	profile, found := ref.claudeStore.FindProfile(from)
	if !found {
		return errAccountPolicyNotFound
	}
	if from == to {
		return nil
	}
	now := time.Now()
	until, held := s.SchedulerRef.AccountBlockedUntil(accounts.ProviderClaude, from, now)
	admissionUntil := s.admission.accountPausedUntil(accounts.ProviderClaude, from, now)
	held = held || !admissionUntil.IsZero()
	if admissionUntil.After(until) {
		until = admissionUntil
	}
	if held {
		return &accountRenameHeldError{until: until}
	}
	instanceDir := profile.Dir
	if instanceDir == "" {
		instanceDir = filepath.Base(ref.claudeStore.InstancePath(from))
	}
	for _, account := range loaded {
		if account.Provider == accounts.ProviderClaude && account.ID != from && strings.EqualFold(account.ID, to) {
			return agentclaude.ErrProfileRenameConflict
		}
	}
	policies, err := ref.policyStore.List()
	if err != nil {
		return err
	}
	if _, exists := policies[accounts.PolicyKey{Provider: accounts.ProviderClaude, AccountID: to}]; exists {
		return agentclaude.ErrProfileRenameConflict
	}
	policy, err := ref.policyStore.Load(accounts.ProviderClaude, from)
	if err != nil {
		return err
	}
	if expectedRevision != "" {
		if err := checkV2PolicyRevision(expectedRevision, v2PolicyRevision(publicID, policy)); err != nil {
			return err
		}
	}
	journal := accountRollbackJournal{Version: accountRollbackJournalVersion, Target: accountRollbackTargetClaudeRename,
		TargetID: from, TargetInstanceDir: instanceDir, TargetStoreDir: ref.claudeStore.Dir,
		RenameTo: to, RenamePolicy: &policy, PolicyStorePath: ref.policyStore.Path(), Progress: accountRollbackPrepared}
	if s.Sessions != nil {
		journal.SessionStorePath = s.Sessions.Path()
	}
	_, err = ref.claudeStore.RenameProfileContext(ctx, from, to, instanceDir, func(agentclaude.Profile) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := writeAccountRollbackJournal(ref.store.StoreDir(), journal); err != nil {
			return err
		}
		return advanceAccountDiskGeneration(ref.store.StoreDir())
	})
	if err != nil {
		return err
	}
	if _, err := reconcileClaudeAccountRename(ctx, ref.store.StoreDir(), journal, advanceAccountDiskGeneration); err != nil {
		return err
	}
	loaded, generation, err := ref.ReloadSnapshot()
	if err != nil {
		return err
	}
	_, _, revision := ref.CredentialSnapshot()
	if s.SchedulerRef != nil {
		s.SchedulerRef.AdvanceAccountGenerationWithAccounts(generation, revision, SchedulerAccounts(loaded))
	}
	ref.InvalidateUsageStatusCache()
	return nil
}

func validateAccountRenameJournal(j accountRollbackJournal) error {
	if j.Progress != accountRollbackPrepared || j.RenamePolicy == nil || j.TargetID == j.RenameTo {
		return errors.New("invalid account rename journal")
	}
	if agentclaude.ValidateProfileNameAllowEmail(j.TargetID) != nil || agentclaude.ValidateProfileNameAllowEmail(j.RenameTo) != nil {
		return errors.New("invalid account rename identity")
	}
	if j.TargetInstanceDir == "" || filepath.Base(j.TargetInstanceDir) != j.TargetInstanceDir || j.TargetInstanceDir == "." || j.TargetInstanceDir == ".." {
		return errors.New("invalid account rename directory")
	}
	for _, path := range []string{j.TargetStoreDir, j.PolicyStorePath} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == string(filepath.Separator) {
			return errors.New("invalid account rename state path")
		}
	}
	if j.SessionStorePath != "" && (!filepath.IsAbs(j.SessionStorePath) || filepath.Clean(j.SessionStorePath) != j.SessionStorePath) {
		return errors.New("invalid account rename session path")
	}
	return nil
}

func reconcileClaudeAccountRename(ctx context.Context, storeDir string, j accountRollbackJournal, publish func(string) error) (bool, error) {
	if err := validateAccountRenameJournal(j); err != nil {
		return false, err
	}
	store := agentclaude.Store{Dir: j.TargetStoreDir}
	if _, err := store.RenameProfileContext(ctx, j.TargetID, j.RenameTo, j.TargetInstanceDir, nil); err != nil {
		return false, err
	}
	policies, err := accounts.NewPolicyStore(j.PolicyStorePath)
	if err != nil {
		return false, err
	}
	if err := policies.Update(accounts.ProviderClaude, j.RenameTo, *j.RenamePolicy); err != nil {
		return false, err
	}
	if j.SessionStorePath != "" {
		sessions, err := session.NewStore(j.SessionStorePath)
		if err != nil {
			return false, err
		}
		if _, err := sessions.ReassignMatching(func(a session.Assignment) bool {
			return a.AccountID == j.TargetID && accountProviderFor(providerForStoredSession(a.AgentType)) == accounts.ProviderClaude
		}, j.RenameTo); err != nil {
			return false, err
		}
	}
	if err := policies.Delete(accounts.ProviderClaude, j.TargetID); err != nil {
		return false, err
	}
	if err := publish(storeDir); err != nil {
		return false, err
	}
	if err := clearAccountRollbackActive(storeDir); err != nil {
		return false, fmt.Errorf("complete account rename: %w", err)
	}
	return true, nil
}
