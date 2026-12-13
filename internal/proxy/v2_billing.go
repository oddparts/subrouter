package proxy

import (
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func (s Server) v2Billing(w http.ResponseWriter, r *http.Request) {
	if id := r.PathValue("id"); id != "" {
		s.v2Credit(w, r, id)
		return
	}
	switch r.URL.Path {
	case v2Base + "/admin/reset-credits":
		s.v2ResetCredits(w, r)
	case v2Base + "/admin/quota-resets":
		s.v2QuotaResets(w, r)
	}
}

func v2BillingAccountError(w http.ResponseWriter, err error) {
	if errors.Is(err, errAccountPolicyNotFound) {
		piError(w, "", http.StatusNotFound, "account_not_found", "Account not found")
		return
	}
	piError(w, "", http.StatusServiceUnavailable, "accounts_unavailable", "Account store unavailable")
}

type v2CreditGrant struct {
	GrantUSD  *float64  `json:"grant_usd"`
	SpentUSD  *float64  `json:"spent_usd"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (s Server) v2Credit(w http.ResponseWriter, r *http.Request, id string) {
	item, err := s.v2Account(r, id)
	if err != nil {
		v2BillingAccountError(w, err)
		return
	}
	account := item.Account
	if accountProviderOrCodex(account) != accounts.ProviderClaude || account.AuthMode != accounts.AuthModeAPIKey {
		piError(w, "", http.StatusUnprocessableEntity, "unsupported_action", "Credit grants require a Claude API key")
		return
	}
	costs := s.claudeCostStore()
	if costs == nil {
		piError(w, "", http.StatusServiceUnavailable, "credit_unavailable", "Credit state unavailable")
		return
	}
	if r.Method == http.MethodPut {
		var grant v2CreditGrant
		if err := v2Decode(r, &grant, 1<<16); err != nil || grant.GrantUSD == nil ||
			*grant.GrantUSD < 0 || *grant.GrantUSD > 1_000_000 || grant.ExpiresAt.IsZero() ||
			grant.SpentUSD != nil && *grant.SpentUSD < 0 {
			piError(w, "", http.StatusBadRequest, "invalid_payload", "Provide grant_usd, expires_at and optional spent_usd")
			return
		}
		if err := costs.setGrant(account.ID, grant.GrantUSD, grant.ExpiresAt, grant.SpentUSD); err != nil {
			piError(w, "", http.StatusInternalServerError, "credit_write_failed", "Credit state write failed")
			return
		}
		if s.SchedulerRef != nil {
			s.SchedulerRef.MarkCreditExhaustedUntil(accounts.ProviderClaude, account.ID, time.Now())
		}
	}
	now := time.Now()
	state := costs.snapshot().Keys[account.ID]
	if state == nil {
		initial := defaultClaudeCreditState(account.AddedAt, now)
		state = &initial
	}
	writeJSON(w, claudeCreditStatusFromView(evaluateClaudeCredit(account.ID, *state, now)))
}

type v2ResetCredit struct {
	Status     string     `json:"status"`
	GrantedAt  *time.Time `json:"granted_at,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	RedeemedAt *time.Time `json:"redeemed_at,omitempty"`
}

func v2ResetDate(value string) *time.Time {
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil
	}
	return piTimestamp(at)
}

func v2CreditFromReset(credit accounts.RateLimitResetCredit, status string) v2ResetCredit {
	return v2ResetCredit{
		Status: status, GrantedAt: v2ResetDate(credit.GrantedAt),
		ExpiresAt: v2ResetDate(credit.ExpiresAt), RedeemedAt: v2ResetDate(credit.RedeemedAt),
	}
}

// Prepare opaque IDs before starting upstream work so a mapping error cannot follow a redeem.
func (s Server) v2StoredResetAccounts() ([]accounts.StoredCodexAccount, map[string]string, error) {
	stored, err := s.AccountRef.store.ListStored()
	if err != nil {
		return nil, nil, err
	}
	ids := make(map[string]string, len(stored))
	rows := stored[:0]
	for _, row := range stored {
		if row.ProviderOrDefault() != accounts.ProviderCodex || row.IsAPIKey() {
			continue
		}
		a, ok := row.Account(row.SourcePath(s.AccountRef.store))
		if !ok {
			continue
		}
		id, err := s.v2IDs.id(a)
		if err != nil {
			return nil, nil, err
		}
		ids[row.Email] = id
		rows = append(rows, row)
	}
	return rows, ids, nil
}

func (s Server) v2ResetCredits(w http.ResponseWriter, r *http.Request) {
	if s.AccountRef == nil {
		piError(w, "", http.StatusServiceUnavailable, "accounts_unavailable", "Account store unavailable")
		return
	}
	stored, ids, err := s.v2StoredResetAccounts()
	if err != nil {
		v2BillingAccountError(w, err)
		return
	}
	type entry struct {
		AccountID string          `json:"account_id"`
		Count     int             `json:"count"`
		Credits   []v2ResetCredit `json:"credits,omitempty"`
		Error     string          `json:"error,omitempty"`
	}
	out := make([]entry, 0, len(stored))
	now := time.Now()
	for _, row := range s.resetCredits(r.Context(), stored) {
		item := entry{AccountID: ids[row.Email]}
		if row.Error != "" {
			item.Error = "Could not read provider reset credits"
		}
		for _, credit := range row.Credits {
			value := v2CreditFromReset(credit, "available")
			if value.ExpiresAt == nil || value.ExpiresAt.After(now) {
				item.Credits = append(item.Credits, value)
			}
		}
		item.Count = len(item.Credits)
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AccountID < out[j].AccountID })
	writeJSON(w, map[string]any{"ok": true, "accounts": out})
}

type v2ResetRequest struct {
	AccountID string `json:"account_id"`
	Selection string `json:"selection"`
	DryRun    *bool  `json:"dry_run"`
	MinWait   int64  `json:"min_wait_seconds"`
}

type v2ResetResult struct {
	AccountID     string                 `json:"account_id"`
	Eligible      bool                   `json:"eligible"`
	Reset         bool                   `json:"reset"`
	DryRun        bool                   `json:"dry_run"`
	Credit        *v2ResetCredit         `json:"credit,omitempty"`
	WindowsBefore []accounts.UsageWindow `json:"windows_before,omitempty"`
	WindowsAfter  []accounts.UsageWindow `json:"windows_after,omitempty"`
	WeeklyWait    int64                  `json:"weekly_wait_seconds,omitempty"`
	CreditExpiry  *time.Time             `json:"credit_expires_at,omitempty"`
	Error         string                 `json:"error,omitempty"`
}

func v2ResetWindows(windows []accounts.UsageWindow) []accounts.UsageWindow {
	var out []accounts.UsageWindow
	for _, window := range windows {
		if window.Feature != "" {
			continue
		}
		switch window.Name {
		case "primary", "secondary", "reached":
			out = append(out, accounts.UsageWindow{
				Name: window.Name, UsedPercent: window.UsedPercent, ResetAt: window.ResetAt,
				LimitWindowSeconds: window.LimitWindowSeconds, ResetAfterSeconds: window.ResetAfterSeconds,
			})
		}
	}
	return out
}

func v2ResetWireResult(id string, dryRun bool, value RateLimitResetResult) v2ResetResult {
	result := v2ResetResult{
		AccountID: id, Eligible: value.Eligible, Reset: value.Reset, DryRun: dryRun,
		WindowsBefore: v2ResetWindows(value.WindowsBefore), WindowsAfter: v2ResetWindows(value.WindowsAfter),
		WeeklyWait: accounts.WeeklyResetWait(value.WindowsBefore), CreditExpiry: v2ResetDate(value.CreditExpiresAt),
	}
	if value.Credit != nil {
		credit := v2CreditFromReset(*value.Credit, "redeemed")
		result.Credit = &credit
	}
	switch {
	case value.Error == "":
	case value.Error == resetMinimumWaitError:
		result.Error = value.Error
	case strings.HasPrefix(value.Error, "account is not cooked;"):
		result.Error = "Account has no exhausted weekly window"
	case value.Error == "no rate-limit reset credits available":
		result.Error = "No provider reset credits available"
	default:
		result.Error = "Could not check or reset the account's quota"
	}
	return result
}

func v2ResetUncertain(result RateLimitResetResult) bool {
	return result.consumeUncertain || result.Reset &&
		(result.Credit == nil || result.Credit.ID == "" || result.Credit.Status != "redeemed")
}

func (s Server) v2QuotaResets(w http.ResponseWriter, r *http.Request) {
	var req v2ResetRequest
	if err := v2Decode(r, &req, 1<<16); err != nil || req.DryRun == nil || req.MinWait < 0 ||
		(req.AccountID == "") == (req.Selection == "") ||
		req.Selection != "" && req.Selection != "best" && req.Selection != "all" {
		piError(w, "", http.StatusBadRequest, "invalid_payload", "Provide dry_run and either account_id or selection; min_wait_seconds must be non-negative")
		return
	}
	if s.AccountRef == nil {
		piError(w, "", http.StatusServiceUnavailable, "accounts_unavailable", "Account store unavailable")
		return
	}
	ctx := r.Context()
	dryRun := *req.DryRun
	var results []RateLimitResetResult
	stored, ids, err := s.v2StoredResetAccounts()
	if err != nil {
		v2BillingAccountError(w, err)
		return
	}
	if req.AccountID != "" {
		item, err := s.v2Account(r, req.AccountID)
		if err != nil {
			v2BillingAccountError(w, err)
			return
		}
		selected := slices.IndexFunc(stored, func(row accounts.StoredCodexAccount) bool {
			return row.Email == item.Account.ID && row.SourcePath(s.AccountRef.store) == item.Account.Source
		})
		if selected < 0 || ids[item.Account.ID] != req.AccountID ||
			accountProviderOrCodex(item.Account) != accounts.ProviderCodex || item.Account.AuthMode != accounts.AuthModeOAuth {
			piError(w, "", http.StatusUnprocessableEntity, "unsupported_action", "Quota resets require a stored Codex OAuth account")
			return
		}
		current, refreshed, err := s.AccountRef.store.RefreshStoredIfExpired(ctx, s.AccountRef.client, stored[selected])
		a, ok := current.Account(current.SourcePath(s.AccountRef.store))
		if err != nil || !ok || a.AuthMode != accounts.AuthModeOAuth || accountProviderOrCodex(a) != accounts.ProviderCodex {
			piError(w, "", http.StatusBadGateway, "account_unavailable", "Provider account unavailable")
			return
		}
		if refreshed {
			s.AccountRef.replace(a)
		}
		results = []RateLimitResetResult{s.redeemAccountWithMinimumWait(ctx, a, dryRun, req.MinWait, nil)}
	} else {
		scan := s.scanStoredRateLimitReset(ctx, req.MinWait, stored)
		sortResetCandidates(scan.candidates, time.Now())
		if req.Selection == "best" && len(scan.candidates) > 1 {
			scan.candidates = scan.candidates[:1]
		}
		results = scan.failures
		for _, candidate := range scan.candidates {
			result := s.redeemAccountWithMinimumWait(ctx, candidate.account, dryRun, req.MinWait, nil)
			if !candidate.creditExpires.IsZero() {
				result.CreditExpiresAt = candidate.creditExpires.UTC().Format(time.RFC3339)
			}
			results = append(results, result)
			if v2ResetUncertain(result) {
				break
			}
		}
	}
	out := make([]v2ResetResult, 0, len(results))
	resetCount := 0
	for _, result := range results {
		if v2ResetUncertain(result) {
			s.AccountRef.InvalidateUsageStatusCache()
			piError(w, "", http.StatusConflict, "operation_uncertain", "Provider reset outcome is unknown; reconcile reset credits before trying again")
			return
		}
		if result.Reset {
			resetCount++
		}
		out = append(out, v2ResetWireResult(ids[result.Email], dryRun, result))
	}
	if resetCount > 0 {
		s.AccountRef.InvalidateUsageStatusCache()
	}
	writeJSON(w, map[string]any{"ok": true, "reset": resetCount, "dry_run": dryRun, "results": out})
}
