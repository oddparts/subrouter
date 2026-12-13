package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
)

var (
	errV2PolicyPreconditionRequired = errors.New("If-Match is required")
	errV2PolicyRevisionConflict     = errors.New("policy revision conflict")
)

type v2PolicyResponse struct {
	Revision string     `json:"revision"`
	Enabled  bool       `json:"enabled"`
	Priority int        `json:"priority"`
	EndsAt   *time.Time `json:"ends_at"`
	RenewsAt *time.Time `json:"renews_at"`
}

type v2RenameRequest struct {
	Name string `json:"name"`
}

type v2RefreshRequest struct {
	AccountID string `json:"account_id"`
}

type v2RefreshResult struct {
	ID        string `json:"id"`
	Checked   bool   `json:"checked"`
	Valid     bool   `json:"valid"`
	Refreshed bool   `json:"refreshed"`
	State     string `json:"state"`
}

func (s Server) v2Policy(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	if path == "/api/v2/admin/accounts/refresh" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			piError(w, "", http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
			return
		}
		s.v2RefreshAccounts(w, r)
		return
	}

	id := r.PathValue("id")
	if id == "" || !v2IdentityIDValid(id) {
		piError(w, "", http.StatusNotFound, "account_not_found", "Account not found")
		return
	}
	accountPath := "/api/v2/admin/accounts/" + id
	switch path {
	case accountPath + "/policy":
		s.v2AccountPolicy(w, r, id)
	case accountPath + "/rename":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			piError(w, "", http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
			return
		}
		s.v2RenameAccount(w, r, id)
	case accountPath:
		if r.Method != http.MethodDelete {
			w.Header().Set("Allow", http.MethodDelete)
			piError(w, "", http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
			return
		}
		s.v2DeleteAccount(w, r, id)
	default:
		piError(w, "", http.StatusNotFound, "not_found", "Not found")
	}
}

func (s Server) v2AccountPolicy(w http.ResponseWriter, r *http.Request, id string) {
	account, err := s.v2Account(r, id)
	if errors.Is(err, errAccountPolicyNotFound) {
		piError(w, "", http.StatusNotFound, "account_not_found", "Account not found")
		return
	}
	if err != nil {
		piError(w, "", http.StatusServiceUnavailable, "api_error", "Cannot read account policy")
		return
	}
	publicID := id
	switch r.Method {
	case http.MethodGet:
		writeV2Policy(w, publicID, account.Policy)
	case http.MethodPatch:
		patch, err := decodeAccountPolicyPatch(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			piError(w, "", http.StatusBadRequest, "invalid_policy", "Invalid account policy")
			return
		}
		if patch.Enabled == nil && patch.Priority == nil && !patch.EndsAt.present && !patch.RenewsAt.present {
			piError(w, "", http.StatusBadRequest, "invalid_policy", "Account policy patch is empty")
			return
		}
		expected, ok := v2ExpectedPolicyRevision(w, r)
		if !ok {
			return
		}
		policy, err := s.updateAccountPolicyWithRevision(r.Context(), accountProviderOrCodex(account.Account), account.Account.ID, publicID, expected, patch)
		if !writeV2PolicyMutationError(w, err) {
			return
		}
		writeV2Policy(w, publicID, policy)
	default:
		w.Header().Set("Allow", "GET, PATCH")
		piError(w, "", http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
	}
}

func (s Server) v2RenameAccount(w http.ResponseWriter, r *http.Request, id string) {
	account, err := s.v2Account(r, id)
	if errors.Is(err, errAccountPolicyNotFound) {
		piError(w, "", http.StatusNotFound, "account_not_found", "Account not found")
		return
	}
	if err != nil {
		piError(w, "", http.StatusServiceUnavailable, "api_error", "Cannot read account")
		return
	}
	if accountProviderOrCodex(account.Account) != accounts.ProviderClaude {
		piError(w, "", http.StatusUnprocessableEntity, "unsupported_provider_action", "This account cannot be renamed")
		return
	}
	if account.Account.AuthMode != accounts.AuthModeOAuth {
		piError(w, "", http.StatusUnprocessableEntity, "unsupported_provider_action", "This account cannot be renamed")
		return
	}
	expected, ok := v2ExpectedPolicyRevision(w, r)
	if !ok {
		return
	}
	var input v2RenameRequest
	if err := v2Decode(r, &input, 1<<20); err != nil || agentclaude.ValidateProfileNameAllowEmail(input.Name) != nil {
		piError(w, "", http.StatusBadRequest, "invalid_request", "Invalid rename request")
		return
	}
	if err := s.renameClaudeAccountWithRevision(r.Context(), account.Account.ID, input.Name, id, expected); err != nil {
		writeV2MutationError(w, err)
		return
	}
	writeJSON(w, map[string]any{"id": id, "renamed": true})
}

func (s Server) v2DeleteAccount(w http.ResponseWriter, r *http.Request, id string) {
	account, err := s.v2Account(r, id)
	if errors.Is(err, errAccountPolicyNotFound) {
		piError(w, "", http.StatusNotFound, "account_not_found", "Account not found")
		return
	}
	if err != nil {
		piError(w, "", http.StatusServiceUnavailable, "api_error", "Cannot read account")
		return
	}
	provider := accountProviderOrCodex(account.Account)
	if provider != accounts.ProviderCodex && provider != accounts.ProviderClaude {
		piError(w, "", http.StatusUnprocessableEntity, "unsupported_provider_action", "This account cannot be removed")
		return
	}
	expected, ok := v2ExpectedPolicyRevision(w, r)
	if !ok {
		return
	}
	if err := s.removeAccountPolicyCredentialWithRevision(r.Context(), provider, account.Account.ID, id, expected); err != nil {
		writeV2MutationError(w, err)
		return
	}
	writeJSON(w, map[string]any{"id": id, "deleted": true})
}

func (s Server) v2RefreshAccounts(w http.ResponseWriter, r *http.Request) {
	if s.AccountRef == nil {
		piError(w, "", http.StatusServiceUnavailable, "account_refresh_unavailable", "Account refresh is unavailable")
		return
	}
	var input v2RefreshRequest
	if err := v2Decode(r, &input, 1<<20); err != nil {
		piError(w, "", http.StatusBadRequest, "invalid_request", "Invalid refresh request")
		return
	}
	all := s.accountListContext(r.Context())
	if input.AccountID != "" {
		account, err := s.v2Account(r, input.AccountID)
		if errors.Is(err, errAccountPolicyNotFound) {
			piError(w, "", http.StatusNotFound, "account_not_found", "Account not found")
			return
		}
		if err != nil {
			piError(w, "", http.StatusServiceUnavailable, "api_error", "Cannot read account")
			return
		}
		all = []accounts.Account{account.Account}
	}
	results := make([]v2RefreshResult, len(all))
	sem := make(chan struct{}, accountFetchConcurrencyFor(len(all)))
	var wg sync.WaitGroup
	var firstErr error
	var errMu sync.Mutex
	for i, account := range all {
		wg.Add(1)
		go func(i int, account accounts.Account) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			status := s.v2RefreshOne(r.Context(), account)
			publicID, err := s.v2IDs.id(account)
			if err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
				return
			}
			state := "not_checked"
			if status.AuthChecked {
				state = "invalid"
				if status.AuthValid {
					state = "valid"
				}
			}
			results[i] = v2RefreshResult{ID: publicID, Checked: status.AuthChecked, Valid: status.AuthValid, Refreshed: status.Refreshed, State: state}
		}(i, account)
	}
	wg.Wait()
	if firstErr != nil {
		piError(w, "", http.StatusServiceUnavailable, "api_error", "Cannot publish account refresh results")
		return
	}
	writeJSON(w, map[string]any{"accounts": results})
}

func (s Server) v2RefreshOne(ctx context.Context, account accounts.Account) AccountStatus {
	status := AccountStatus{ID: account.ID, Provider: account.Provider, AuthMode: account.AuthMode}
	if account.AuthMode != accounts.AuthModeOAuth {
		return status
	}
	if s.AccountRef != nil {
		switch accountProviderOrCodex(account) {
		case accounts.ProviderCodex:
			stored, found, err := s.AccountRef.store.FindStored(account.ID)
			if err != nil {
				status.AuthChecked = true
				status.Error = "refresh failed"
				return status
			}
			if found {
				return s.AccountRef.storedAccountStatus(ctx, stored)
			}
		case accounts.ProviderClaude:
			profile, found := s.AccountRef.claudeStore.FindProfile(account.ID)
			if found {
				return s.AccountRef.claudeProfileStatus(ctx, profile)
			}
		}
	}
	if s.RefreshAccountFn == nil && s.AccountRef != nil && !hasOAuthSource(s.AccountRef, account.Provider) {
		return status
	}
	refreshed, err := s.refreshAccount(ctx, account)
	status.AuthChecked = true
	status.AuthValid = err == nil
	status.Refreshed = err == nil && refreshed.CredentialIdentity() != account.CredentialIdentity()
	if err != nil {
		status.Error = "refresh failed"
	}
	return status
}

func hasOAuthSource(ref *AccountRef, provider accounts.Provider) bool {
	for _, source := range ref.oauthSources {
		if source != nil && source.Provider() == provider {
			return true
		}
	}
	return false
}

func v2PolicyRevision(id string, policy accounts.AccountPolicy) string {
	value := struct {
		ID       string    `json:"id"`
		Enabled  bool      `json:"enabled"`
		Priority int       `json:"priority"`
		EndsAt   time.Time `json:"ends_at"`
		RenewsAt time.Time `json:"renews_at"`
	}{id, policy.Enabled, policy.Priority, policy.EndsAt.UTC(), policy.RenewsAt.UTC()}
	body, _ := json.Marshal(value)
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func checkV2PolicyRevision(expected, current string) error {
	if expected == "" {
		return errV2PolicyPreconditionRequired
	}
	if expected != current {
		return errV2PolicyRevisionConflict
	}
	return nil
}

func v2ExpectedPolicyRevision(w http.ResponseWriter, r *http.Request) (string, bool) {
	revision := strings.TrimSpace(r.Header.Get("If-Match"))
	if revision == "" {
		piError(w, "", http.StatusPreconditionRequired, "precondition_required", "If-Match is required")
		return "", false
	}
	return revision, true
}

func writeV2Policy(w http.ResponseWriter, id string, policy accounts.AccountPolicy) {
	revision := v2PolicyRevision(id, policy)
	w.Header().Set("ETag", revision)
	response := v2PolicyResponse{Revision: revision, Enabled: policy.Enabled, Priority: policy.Priority}
	if !policy.EndsAt.IsZero() {
		value := policy.EndsAt.UTC()
		response.EndsAt = &value
	}
	if !policy.RenewsAt.IsZero() {
		value := policy.RenewsAt.UTC()
		response.RenewsAt = &value
	}
	writeJSON(w, response)
}

func writeV2PolicyMutationError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return true
	}
	switch {
	case errors.Is(err, errAccountPolicyNotFound):
		piError(w, "", http.StatusNotFound, "account_not_found", "Account not found")
	case errors.Is(err, errAccountPolicyAmbiguous):
		piError(w, "", http.StatusConflict, "account_conflict", "Account is ambiguous")
	case errors.Is(err, errV2PolicyPreconditionRequired):
		piError(w, "", http.StatusPreconditionRequired, "precondition_required", "If-Match is required")
	case errors.Is(err, errV2PolicyRevisionConflict):
		piError(w, "", http.StatusConflict, "revision_conflict", "Policy revision has changed")
	default:
		var priority *accounts.PriorityValidationError
		if errors.As(err, &priority) {
			piError(w, "", http.StatusUnprocessableEntity, "invalid_policy", "Invalid account policy")
		} else {
			piError(w, "", http.StatusInternalServerError, "api_error", "Cannot update account policy")
		}
	}
	return false
}

func writeV2MutationError(w http.ResponseWriter, err error) {
	var held *accountRenameHeldError
	switch {
	case errors.Is(err, errAccountPolicyNotFound), errors.Is(err, agentclaude.ErrProfileRenameNotFound):
		piError(w, "", http.StatusNotFound, "account_not_found", "Account not found")
	case errors.Is(err, errAccountPolicyAmbiguous), errors.Is(err, agentclaude.ErrProfileRenameConflict):
		piError(w, "", http.StatusConflict, "account_conflict", "Account update conflicts with current state")
	case errors.Is(err, errTenantStoredRemovalCredentialChanged):
		piError(w, "", http.StatusConflict, "account_conflict", "Account changed during removal")
	case errors.As(err, &held):
		if !held.until.IsZero() {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(time.Until(held.until).Seconds())))))
		}
		piError(w, "", http.StatusConflict, "account_unavailable", "Account cannot be renamed while held")
	case errors.Is(err, errAccountPolicyRemovalUnsupported), errors.Is(err, errAccountRenameUnsupported):
		piError(w, "", http.StatusUnprocessableEntity, "unsupported_provider_action", "This account action is unsupported")
	case errors.Is(err, errV2PolicyPreconditionRequired):
		piError(w, "", http.StatusPreconditionRequired, "precondition_required", "If-Match is required")
	case errors.Is(err, errV2PolicyRevisionConflict):
		piError(w, "", http.StatusConflict, "revision_conflict", "Policy revision has changed")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		piError(w, "", http.StatusRequestTimeout, "request_cancelled", "Account action did not complete")
	default:
		piError(w, "", http.StatusInternalServerError, "api_error", "Account action failed")
	}
}
