package proxy

import (
	"errors"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentantigravity "oddparts.dev/subrouter/internal/agents/antigravity"
	agentqwen "oddparts.dev/subrouter/internal/agents/qwen"
	"oddparts.dev/subrouter/internal/agents/qwensubscription"
)

type v2ImportRequest struct {
	accountImportRequest
	Upload          *tenantAccountUpload `json:"upload,omitempty"`
	TargetAccountID string               `json:"target_account_id,omitempty"`
}

type v2ImportAvailability struct {
	OK                           bool     `json:"ok"`
	Providers                    []string `json:"providers"`
	TenantUploadProviders        []string `json:"tenant_upload_providers"`
	QwenSubscriptionQuota        bool     `json:"qwen_subscription_quota"`
	QwenSubscriptionQuotaVersion int      `json:"qwen_subscription_quota_version"`
}

func (s Server) v2ImportAvailability(r *http.Request) v2ImportAvailability {
	_, quota := s.AccountRef.qwenSubscriptionStore()
	providers := append([]string{"codex", "claude"}, keyedProviderNames()...)
	if !quota {
		providers = slices.DeleteFunc(providers, func(provider string) bool {
			return provider == string(accounts.ProviderQwenOAuth)
		})
	}
	if _, configured := s.AccountRef.antigravityStore(); configured {
		providers = append(providers, string(accounts.ProviderAntigravity))
	}
	uploadProviders := []string{}
	if v2Tenant(r) {
		uploadProviders = []string{"codex", "claude", "openai-apikey", "anthropic-apikey"}
	}
	return v2ImportAvailability{
		OK: true, Providers: providers, TenantUploadProviders: uploadProviders,
		QwenSubscriptionQuota: quota, QwenSubscriptionQuotaVersion: qwensubscription.QuotaSessionVersion,
	}
}

func (s Server) v2Imports(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/qwen-console"):
		s.v2QwenConsole(w, r)
		return
	case strings.HasSuffix(r.URL.Path, "/claude-web-balance"):
		s.v2ClaudeWebBalance(w, r)
		return
	}
	if s.AccountRef == nil || s.CredentialBroker != nil {
		piError(w, "", http.StatusServiceUnavailable, "import_unavailable", "Account import is unavailable")
		return
	}
	availability := s.v2ImportAvailability(r)
	if r.Method == http.MethodGet {
		writeJSON(w, availability)
		return
	}
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		piError(w, "", http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return
	}
	var input v2ImportRequest
	if err := v2Decode(r, &input, maxAccountImportBodyBytes); err != nil {
		v2ImportDecodeError(w, err)
		return
	}
	enrollment := input.accountImportRequest
	if input.Upload != nil {
		if !v2Tenant(r) {
			piError(w, "", http.StatusUnprocessableEntity, "unsupported_action", "Tenant upload requires a tenant account pool")
			return
		}
		if enrollment != (accountImportRequest{}) || input.Upload.TargetAccountID != "" {
			piError(w, "", http.StatusBadRequest, "invalid_request", "Submit a single upload and use target_account_id to select a repair target")
			return
		}
		s.v2TenantImport(w, r, *input.Upload, input.TargetAccountID)
		return
	}
	if input.TargetAccountID != "" {
		piError(w, "", http.StatusBadRequest, "invalid_request", "A repair target requires a tenant upload")
		return
	}
	canonicalizeAccountImportProvider(&enrollment)
	if !slices.Contains(availability.Providers, string(enrollment.Provider)) {
		piError(w, "", http.StatusUnprocessableEntity, "unsupported_provider", "This provider is unavailable for account import")
		return
	}
	if (enrollment.Kimi != nil && enrollment.Kimi.Remove) || (enrollment.Antigravity != nil && enrollment.Antigravity.Remove) ||
		(enrollment.QwenSubscription != nil && enrollment.QwenSubscription.Remove) {
		piError(w, "", http.StatusUnprocessableEntity, "unsupported_action", "Use the account deletion endpoint to remove a credential")
		return
	}
	privateID, err := s.installImportedAccount(r.Context(), enrollment)
	if err != nil {
		v2ImportMutationError(w, err)
		return
	}
	s.v2ImportedAccount(w, r, enrollment.Provider, privateID)
}

func (s Server) v2TenantImport(w http.ResponseWriter, r *http.Request, upload tenantAccountUpload, targetID string) {
	var provider accounts.Provider
	var mode accounts.AuthMode
	switch strings.ToLower(strings.TrimSpace(upload.Provider)) {
	case "codex":
		provider, mode = accounts.ProviderCodex, accounts.AuthModeOAuth
	case "claude":
		provider, mode = accounts.ProviderClaude, accounts.AuthModeOAuth
	case "openai-apikey":
		provider, mode = accounts.ProviderCodex, accounts.AuthModeAPIKey
	case "anthropic-apikey":
		provider, mode = accounts.ProviderClaude, accounts.AuthModeAPIKey
	default:
		piError(w, "", http.StatusUnprocessableEntity, "unsupported_provider", "This provider is unavailable for tenant upload")
		return
	}
	if targetID != "" {
		target, err := s.v2Account(r, targetID)
		if err != nil {
			v2ImportAccountError(w, err)
			return
		}
		if accountProviderOrCodex(target.Account) != provider || target.Account.AuthMode != mode {
			piError(w, "", http.StatusConflict, "account_conflict", "The upload provider does not match the repair target")
			return
		}
		upload.TargetAccountID = target.Account.ID
		upload.AccountID = target.Account.ID
	}
	result, err := s.uploadTenantAccount(r.Context(), upload)
	if err != nil {
		v2ImportMutationError(w, err)
		return
	}
	s.v2ImportedAccount(w, r, provider, result.ID)
}

func (s Server) v2ImportedAccount(w http.ResponseWriter, r *http.Request, provider accounts.Provider, privateID string) {
	for _, account := range s.accountListContext(r.Context()) {
		if account.ID == privateID && accountProviderOrCodex(account) == provider {
			id, err := s.v2IDs.id(account)
			if err == nil {
				writeJSON(w, map[string]any{"ok": true, "provider": provider, "account_id": id})
				return
			}
			break
		}
	}
	piError(w, "", http.StatusServiceUnavailable, "import_result_unavailable", "The import was applied but the public account ID is unavailable")
}

func (s Server) v2QwenConsole(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	selected, err := s.v2Account(r, id)
	if err != nil {
		v2ImportAccountError(w, err)
		return
	}
	account := selected.Account
	if account.Provider != accounts.ProviderQwenToken || account.AuthMode != accounts.AuthModeAPIKey {
		piError(w, "", http.StatusUnprocessableEntity, "unsupported_action", "Console credentials require a Qwen Token Plan account")
		return
	}
	var input struct {
		Credential agentqwen.ConsoleCredential `json:"credential"`
	}
	if err := v2Decode(r, &input, 1<<20); err != nil {
		v2ImportDecodeError(w, err)
		return
	}
	if input.Credential.Account != "" && !validTenantAccountText(input.Credential.Account) {
		piError(w, "", http.StatusBadRequest, "invalid_request", "Invalid Qwen console account label")
		return
	}
	if s.AccountRef != nil {
		err = saveQwenConsoleCredentialMutation(r.Context(), s.AccountRef, account.ID, input.Credential)
	} else {
		err = agentqwen.SaveConsoleCredentialIn(agentqwen.DefaultConsoleRoot(), account.ID, input.Credential)
	}
	if err != nil {
		piError(w, "", http.StatusBadRequest, "invalid_qwen_console_credential", "Could not save the Qwen console credential")
		return
	}
	if s.AccountRef != nil {
		s.AccountRef.InvalidateUsageStatusCache()
	}
	writeJSON(w, map[string]any{"ok": true, "account_id": id})
}

func (s Server) v2ClaudeWebBalance(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	selected, err := s.v2Account(r, id)
	if err != nil {
		v2ImportAccountError(w, err)
		return
	}
	account := selected.Account
	email := strings.ToLower(strings.TrimSpace(account.Email))
	if account.Provider != accounts.ProviderClaude || account.AuthMode != accounts.AuthModeOAuth || !strings.Contains(email, "@") || len(email) > 254 {
		piError(w, "", http.StatusUnprocessableEntity, "unsupported_action", "Balance observations require a Claude OAuth account with a known email")
		return
	}
	if s.claudeWebBalances == nil {
		piError(w, "", http.StatusServiceUnavailable, "balance_unavailable", "Balance storage is unavailable")
		return
	}
	var input struct {
		BalanceCents *float64  `json:"balance_cents"`
		ObservedAt   time.Time `json:"observed_at"`
	}
	if err := v2Decode(r, &input, 1<<16); err != nil {
		v2ImportDecodeError(w, err)
		return
	}
	if input.BalanceCents == nil || *input.BalanceCents < 0 || input.ObservedAt.IsZero() || input.ObservedAt.After(s.claudeWebBalances.now().Add(5*time.Minute)) {
		piError(w, "", http.StatusBadRequest, "invalid_request", "A nonnegative balance and a valid observation time are required")
		return
	}
	if err := s.claudeWebBalances.save(email, *input.BalanceCents, "push", input.ObservedAt.UTC()); err != nil {
		if errors.Is(err, errClaudeWebBalanceConflict) {
			piError(w, "", http.StatusConflict, "balance_conflict", "A newer or conflicting balance was already recorded")
		} else {
			piError(w, "", http.StatusInternalServerError, "balance_write_failed", "Could not save the balance observation")
		}
		return
	}
	writeJSON(w, map[string]any{"ok": true, "account_id": id})
}

func v2ImportAccountError(w http.ResponseWriter, err error) {
	if errors.Is(err, errAccountPolicyNotFound) {
		piError(w, "", http.StatusNotFound, "account_not_found", "Account not found")
	} else {
		piError(w, "", http.StatusServiceUnavailable, "account_unavailable", "Account inventory is unavailable")
	}
}

func v2ImportDecodeError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		piError(w, "", http.StatusRequestEntityTooLarge, "request_too_large", "Credential submission is too large")
	} else {
		piError(w, "", http.StatusBadRequest, "invalid_request", "Invalid JSON payload")
	}
}

func v2ImportMutationError(w http.ResponseWriter, err error) {
	var uploadErr *tenantAccountUploadError
	var capacityErr *accountImportCapacityError
	var inventoryErr *accountImportInventoryUnavailableError
	var collisionErr *accounts.StorageKeyCollisionError
	var validationErr *accountImportValidationError
	switch {
	case errors.As(err, &collisionErr), errors.Is(err, agentantigravity.ErrManagedIdentityExists), errors.As(err, &uploadErr) && uploadErr.status == http.StatusConflict:
		piError(w, "", http.StatusConflict, "account_conflict", "The import conflicts with an existing account or repair target")
	case errors.As(err, &inventoryErr):
		piError(w, "", http.StatusServiceUnavailable, "import_unavailable", "The account inventory is unavailable")
	case errors.As(err, &capacityErr):
		piError(w, "", http.StatusInsufficientStorage, "account_capacity", "The account pool has reached its import capacity")
	case errors.As(err, &validationErr), errors.As(err, &uploadErr) && uploadErr.status == http.StatusBadRequest:
		piError(w, "", http.StatusBadRequest, "invalid_credential", "The provider rejected the credential or the import payload is invalid")
	default:
		piError(w, "", http.StatusInternalServerError, "import_failed", "Could not complete account import")
	}
}
