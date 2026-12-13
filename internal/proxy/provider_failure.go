package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

// Interpret provider evidence while leaving scheduler changes to the executor.
func classifyProviderFailure(provider accounts.Provider, mode accounts.AuthMode, pool string, status int, header http.Header, body []byte) recoveryDecision {
	decision := recoveryDecision{Kind: recoveryNone, Scope: recoveryUnknownScope, Action: recoveryPass}
	if len(body) > int(usageLimitInspectMaxBytes) {
		body = nil
	}
	event := providerFailureEvent(body)
	code, _ := codexFailureCodeAndMessage(event)
	if code == "" {
		code = codexFailureErrorType(event)
	}
	code = strings.ToLower(strings.TrimSpace(code))
	observed := func(kind recoveryKind, scope recoveryScope, action recoveryAction, evidence string) recoveryDecision {
		return recoveryDecision{Kind: kind, Scope: scope, Action: action, Evidence: evidence, RetryAt: retryAfterExpiry(header, time.Now())}
	}
	if provider == accounts.ProviderClaude {
		if status >= 400 && status < 500 && mode == accounts.AuthModeAPIKey && claudeCreditExhaustedMessage(body) {
			return observed(recoveryCredit, recoveryCredentialScope, recoveryAlternate, "billing_refusal")
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden && persistentAuthorizationDenialJSON(body) {
			return observed(recoveryAuth, recoveryCredentialScope, recoveryAlternate, "credential_rejection")
		}
		if claudeResponseRejectedForPool(header, pool) {
			scope := recoveryModelScope
			if claudeRejectionIsExplicitlyAccountWide(status, header) {
				scope = recoveryAccountScope
			}
			return observed(recoveryQuota, scope, recoveryAlternate, "quota_headers")
		}
		if status == http.StatusTooManyRequests {
			return observed(recoveryThrottle, recoveryRequestScope, recoveryAlternate, "http_429")
		}
		if status >= 500 {
			return observed(recoveryCapacity, recoveryProviderScope, recoveryAlternate, "http_5xx")
		}
		if status >= 400 {
			return observed(recoveryRequest, recoveryRequestScope, recoveryPass, "request_rejection")
		}
		return decision
	}
	if provider == accounts.ProviderAntigravity && status == http.StatusTooManyRequests {
		// RESOURCE_EXHAUSTED can also mean a temporary capacity throttle.
		detail, _ := event["error"].(map[string]any)
		if stringField(detail, "status") == "RESOURCE_EXHAUSTED" && strings.Contains(strings.ToLower(stringField(detail, "message")), "quota exhausted") {
			return observed(recoveryQuota, recoveryModelScope, recoveryAlternate, "gemini_quota")
		}
	}
	if provider == accounts.ProviderKimi && status == http.StatusUnauthorized && kimiModelCapabilityErrorJSON(body) {
		return observed(recoveryModel, recoveryModelScope, recoveryAlternate, "model_capability")
	}
	if status == http.StatusUnauthorized || (status == http.StatusBadRequest || status == http.StatusForbidden) && credentialUnauthorizedJSON(body) {
		return observed(recoveryAuth, recoveryCredentialScope, recoveryAlternate, "credential_rejection")
	}
	if provider == accounts.ProviderKimi {
		sample := &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(body))}
		limited, exhausted, _ := responseKimiUsageLimit(sample)
		if limited {
			if exhausted {
				return observed(recoveryQuota, recoveryAccountScope, recoveryAlternate, "provider_quota_message")
			}
			return observed(recoveryThrottle, recoveryRequestScope, recoveryAlternate, "provider_concurrency_message")
		}
	}
	if provider == accounts.ProviderDeepSeek && status == http.StatusPaymentRequired {
		return observed(recoveryCredit, recoveryCredentialScope, recoveryAlternate, "http_402")
	}
	if provider.Family() == accounts.ProviderQwen {
		var envelope qwenErrorEnvelope
		if responseStatusCanExhaust(status) && json.Unmarshal(qwenErrorJSON(body), &envelope) == nil && envelope.quotaFailureFor(provider) {
			if qwenPlanProvider(provider) && envelope.modelFreeTierSpent() {
				return observed(recoveryModel, recoveryModelScope, recoveryAlternate, "free_tier_spent")
			}
			return observed(recoveryQuota, recoveryAccountScope, recoveryAlternate, "provider_quota_error")
		}
		if status == http.StatusTooManyRequests {
			if provider == accounts.ProviderQwenOAuth {
				return observed(recoveryQuota, recoveryAccountScope, recoveryAlternate, "subscription_http_429")
			}
			return observed(recoveryThrottle, recoveryRequestScope, recoveryAlternate, "request_rate_limit")
		}
		if qwenPlanProvider(provider) && responseStatusCanExhaust(status) {
			return observed(recoveryRequest, recoveryRequestScope, recoveryPass, "request_rejection")
		}
	}
	if status >= 400 && status < 500 && (usageLimitCode(code) || code == "quota_exceeded" || code == "usage_not_included" || usageLimitMap(event)) || status >= 200 && status < 300 && (stringField(event, "type") == "error" || stringField(event, "type") == "response.failed") && (usageLimitCode(code) || code == "quota_exceeded" || code == "usage_not_included" || usageLimitMap(event)) {
		kind := recoveryQuota
		scope := recoveryAccountScope
		if code == "credit_balance_exhausted" || code == "insufficient_quota" || code == "insufficient_credits" {
			kind = recoveryCredit
			scope = recoveryCredentialScope
		}
		return observed(kind, scope, recoveryAlternate, "provider_error_code")
	}
	if status == http.StatusTooManyRequests || code == "rate_limit_exceeded" {
		return observed(recoveryThrottle, recoveryRequestScope, recoveryAlternate, "request_rate_limit")
	}
	if status >= 500 {
		return observed(recoveryCapacity, recoveryProviderScope, recoveryAlternate, "http_5xx")
	}
	if code == "model_not_found" || code == "model_not_supported" || code == "permission_denied" {
		return observed(recoveryModel, recoveryModelScope, recoveryPass, "model_or_permission_error")
	}
	if status >= 400 {
		return observed(recoveryRequest, recoveryRequestScope, recoveryPass, "request_rejection")
	}
	return decision
}

// inspectProviderFailure preserves the upstream body exactly. It reads only an
// error envelope; successful streaming bodies remain owned by their protocol.
func inspectProviderFailure(provider accounts.Provider, mode accounts.AuthMode, pool string, response *http.Response) (recoveryDecision, error) {
	if response == nil {
		return recoveryDecision{}, nil
	}
	if response.StatusCode < 400 || response.Body == nil {
		return classifyProviderFailure(provider, mode, pool, response.StatusCode, response.Header, nil), nil
	}
	body := response.Body
	prefix, err := io.ReadAll(io.LimitReader(body, usageLimitInspectMaxBytes+1))
	response.Body = prefixReadCloser{Reader: io.MultiReader(bytes.NewReader(prefix), body), Closer: body}
	if err != nil {
		return recoveryDecision{}, err
	}
	return classifyProviderFailure(provider, mode, pool, response.StatusCode, response.Header, prefix), nil
}

func (d recoveryDecision) holdsCredential() bool {
	return d.Kind == recoveryAuth || d.Kind == recoveryCredit || d.Kind == recoveryQuota
}

// providerFailureEvent accepts both an error envelope and the exact JSON data
// of a bounded failed SSE event. Ordinary output text is never an error code.
func providerFailureEvent(body []byte) map[string]any {
	var event map[string]any
	if json.Unmarshal(body, &event) == nil {
		return event
	}
	for _, line := range bytes.Split(body, []byte("\n")) {
		data, found := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
		if !found {
			continue
		}
		var next map[string]any
		if json.Unmarshal(bytes.TrimSpace(data), &next) == nil && (stringField(next, "type") == "error" || stringField(next, "type") == "response.failed") {
			return next
		}
	}
	return nil
}

func (s Server) markCreditRefusalForAccount(account accounts.Account, until time.Time) bool {
	if account.ID == "" || s.SchedulerRef == nil {
		return false
	}
	if s.AccountRef == nil {
		s.SchedulerRef.MarkCreditExhaustedUntil(schedulerAccountProvider(account.Provider), account.ID, until)
		return true
	}
	loaded, generation, revision := s.AccountRef.CredentialSnapshot()
	return s.SchedulerRef.MarkCreditExhaustedForSnapshot(schedulerAccountProvider(account.Provider), account.ID, account.CredentialIdentity(), until, generation, revision, SchedulerAccounts(loaded))
}
