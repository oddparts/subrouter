package proxy

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"oddparts.dev/subrouter/internal/accounting"
	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/session"
)

// Recovery policy describes evidence and caller authority. The existing
// upstreamAttempt still owns execution, bodies, admission and retry budgets.
type recoveryKind string
type recoveryScope string
type recoveryAction string

const (
	recoveryNone            recoveryKind   = ""
	recoveryAuth            recoveryKind   = "authentication"
	recoveryCredit          recoveryKind   = "credit"
	recoveryQuota           recoveryKind   = "quota"
	recoveryThrottle        recoveryKind   = "throttle"
	recoveryCapacity        recoveryKind   = "capacity"
	recoveryModel           recoveryKind   = "model"
	recoveryRequest         recoveryKind   = "request"
	recoveryUnknown         recoveryKind   = "unknown"
	recoveryCredentialScope recoveryScope  = "credential"
	recoveryAccountScope    recoveryScope  = "account"
	recoveryModelScope      recoveryScope  = "model"
	recoveryRequestScope    recoveryScope  = "request"
	recoveryProviderScope   recoveryScope  = "provider"
	recoveryUnknownScope    recoveryScope  = "unknown"
	recoveryPass            recoveryAction = "pass_through"
	recoveryAlternate       recoveryAction = "alternate"
)

type recoveryDecision struct {
	Kind     recoveryKind
	Scope    recoveryScope
	Action   recoveryAction
	Evidence string
	RetryAt  time.Time
}

func (d recoveryDecision) allowsAlternate() bool {
	return d.Action == recoveryAlternate
}

type recoveryEligibility struct {
	Allowed bool
	Reason  string
}

// recoveryAuthority is a local authorization fact, never an upstream header.
// Internal re-entry can narrow it, but cannot replenish caller authority.
type recoveryAuthority struct {
	noRetry bool
	blocked string
}
type recoveryAuthorityKey struct{}

func recoveryAuthorityFrom(ctx context.Context) recoveryAuthority {
	authority, _ := ctx.Value(recoveryAuthorityKey{}).(recoveryAuthority)
	if state := recoveryState(ctx); state != nil {
		state.mu.Lock()
		if state.authority.noRetry {
			authority.noRetry = true
		}
		if state.authority.blocked != "" {
			authority.blocked = state.authority.blocked
		}
		state.mu.Unlock()
	}
	return authority
}
func captureRecoveryAuthority(ctx context.Context, noRetry, forced bool) context.Context {
	authority := recoveryAuthorityFrom(ctx)
	authority.noRetry = authority.noRetry || noRetry
	if authority.blocked == "" && forced {
		authority.blocked = "account_pinned"
	}
	if state := recoveryState(ctx); state != nil {
		state.mu.Lock()
		authority.noRetry = authority.noRetry || state.authority.noRetry
		if state.authority.blocked != "" {
			authority.blocked = state.authority.blocked
		}
		state.authority = authority
		state.mu.Unlock()
	}
	return context.WithValue(ctx, recoveryAuthorityKey{}, authority)
}

// recoveryEligibilityFor keeps authority separate from provider failures. An
// alternate account cannot expand a hard pin.
func recoveryEligibilityFor(provider accounts.Provider, mode accounts.AuthMode, req *http.Request, replayable, forced bool) recoveryEligibility {
	authority := recoveryAuthority{}
	if req != nil {
		authority = recoveryAuthorityFrom(req.Context())
	}
	switch {
	case req == nil:
		return recoveryEligibility{Reason: "missing_request"}
	case subrouterNoRetryRequest(req) || authority.noRetry:
		return recoveryEligibility{Reason: "caller_no_retry"}
	case authority.blocked != "":
		return recoveryEligibility{Reason: authority.blocked}
	case forced:
		return recoveryEligibility{Reason: "account_pinned"}
	case !recoveryOperationSupported(provider, mode, req):
		return recoveryEligibility{Reason: "operation_not_replayable"}
	case !replayable:
		return recoveryEligibility{Reason: "body_not_replayable"}
	}
	_, keyed := keyedProviderFor(provider)
	if mode == accounts.AuthModeOAuth && (provider == accounts.ProviderCodex || provider == accounts.ProviderClaude || provider == accounts.ProviderAntigravity || keyed) || mode == accounts.AuthModeAPIKey && (provider == accounts.ProviderCodex || provider == accounts.ProviderClaude || keyed) {
		return recoveryEligibility{Allowed: true}
	}
	return recoveryEligibility{Reason: "credential_mode_not_supported"}
}

type codexPlatformContextKey struct{}

func requestBackendMode(ctx context.Context, provider accounts.Provider) accounts.AuthMode {
	if provider == accounts.ProviderCodex && ctx.Value(codexPlatformContextKey{}) == true {
		return accounts.AuthModeAPIKey
	}
	return claudeCodeBackendMode(ctx)
}

func codexChatCompletionsPath(path string) bool {
	return path == "/chat/completions" || path == "/v1/chat/completions"
}

func recoveryOperationSupported(provider accounts.Provider, mode accounts.AuthMode, r *http.Request) bool {
	if r == nil || r.Method != http.MethodPost {
		return false
	}
	// Platform's Chat Completions is independent of ChatGPT's Responses routes.
	if provider == accounts.ProviderCodex && mode == accounts.AuthModeAPIKey && codexChatCompletionsPath(r.URL.Path) {
		return true
	}
	return retryableUpstreamPostRequest(provider, r)
}

// The logical/native frontend installs this state after authorization. Inner
// handler re-entry shares the physical bound without sharing tried-set scopes.
type recoveryContextKey struct{}
type logicalRecovery struct {
	budget    *attemptBudget
	remaining atomic.Int64
	started   atomic.Bool
	authority recoveryAuthority
	mu        sync.Mutex
	decision  recoveryDecision
	observed  bool
}

var errRecoveryBudgetExhausted = errors.New("logical request attempt budget exhausted")

func withRecoveryBudget(ctx context.Context, maxAttempts int) context.Context {
	if recoveryState(ctx) != nil {
		return ctx
	}
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	state := &logicalRecovery{budget: newAttemptBudgetWithQuota(maxAttempts-1, maxAttempts-1)}
	state.remaining.Store(int64(maxAttempts))
	state.budget.sendRemaining = &state.remaining
	return context.WithValue(ctx, recoveryContextKey{}, state)
}
func recoveryState(ctx context.Context) *logicalRecovery {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(recoveryContextKey{}).(*logicalRecovery)
	return state
}
func requestAttemptBudget(ctx context.Context, retries, quotaRetries int) *attemptBudget {
	if state := recoveryState(ctx); state != nil {
		return state.budget
	}
	return newAttemptBudgetWithQuota(retries, quotaRetries)
}
func clearRecoveryOutcome(ctx context.Context) {
	if state := recoveryState(ctx); state != nil {
		state.mu.Lock()
		state.decision = recoveryDecision{}
		state.observed = false
		state.mu.Unlock()
	}
}
func recoveryOutcome(ctx context.Context) (recoveryDecision, bool) {
	if state := recoveryState(ctx); state != nil {
		state.mu.Lock()
		defer state.mu.Unlock()
		return state.decision, state.observed
	}
	return recoveryDecision{}, false
}
func noteRecoverySelectionFailure(ctx context.Context, err error) {
	var exhausted *poolExhaustedError
	if errors.As(err, &exhausted) {
		noteRecoveryOutcome(ctx, recoveryDecision{
			Kind: recoveryQuota, Scope: recoveryProviderScope, Action: recoveryAlternate,
			Evidence: "eligible_pool_exhausted", RetryAt: exhausted.nextAvailable,
		})
	}
}

func noteRecoveryOutcome(ctx context.Context, decision recoveryDecision) {
	if state := recoveryState(ctx); state != nil {
		state.mu.Lock()
		state.decision = decision
		state.observed = true
		state.mu.Unlock()
	}
}
func recoveryMaySwitchRoute(r *http.Request) bool {
	if r == nil || subrouterNoRetryRequest(r) {
		return false
	}
	if authority := recoveryAuthorityFrom(r.Context()); authority.noRetry || authority.blocked != "" {
		return false
	}
	_, forced, err := session.ExtractAccountIDWithPresence(r)
	return err == nil && !forced
}

// recoveryBudgetAvailable lets adapters retain the last provider refusal when
// another physical send cannot start. It never replenishes the shared budget.
func recoveryBudgetAvailable(ctx context.Context) bool {
	state := recoveryState(ctx)
	if state == nil {
		return true
	}
	if recoveryAuthorityFrom(ctx).noRetry && state.started.Load() {
		return false
	}
	return state.remaining.Load() > 0
}

func consumeRecoverySend(ctx context.Context) bool {
	state := recoveryState(ctx)
	if state == nil {
		return true
	}
	if recoveryAuthorityFrom(ctx).noRetry && !state.started.CompareAndSwap(false, true) {
		return false
	}
	for {
		remaining := state.remaining.Load()
		if remaining <= 0 {
			return false
		}
		if state.remaining.CompareAndSwap(remaining, remaining-1) {
			state.started.Store(true)
			return true
		}
	}
}

func beginRecoverySend(req *http.Request) error {
	if req.Method != http.MethodPost || consumeRecoverySend(req.Context()) {
		return nil
	}
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return errRecoveryBudgetExhausted
}

// recoveryPhysicalTransport is below admission and every retry layer. A native
// adapter may re-enter the handler, but no re-entry can create another send budget.
type recoveryPhysicalTransport struct {
	base    http.RoundTripper
	attempt *upstreamAttempt
}

func (t recoveryPhysicalTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if allowed, ok := req.Context().Value(piEligibilityKey{}).(piEligibility); ok {
		var err error
		current := t.attempt.current()
		if repaired, ok := attemptAccount(req.Context()); ok && req.Method == http.MethodGet && repaired.ID == current.ID && repaired.Provider == current.Provider {
			current = repaired
		}
		req, err = allowed.prepare(req, current)
		if err != nil {
			return nil, err
		}
	}
	// Discovery can re-enter the handler without spending inference attempts.
	if req.Method != http.MethodPost {
		return t.base.RoundTrip(req)
	}
	if err := beginRecoverySend(req); err != nil {
		return nil, err
	}
	account := t.attempt.current()
	var calibration *v2CalibrationAttempt
	if server := t.attempt.server; server != nil && server.v2Calibration != nil && len(server.v2Calibration.exclusive) != 0 {
		calibration = server.v2Calibration.begin(account, time.Now())
	}
	var started time.Time
	var event accounting.Event
	if accountingRequestFrom(req.Context()) != nil && req.Context().Err() == nil &&
		(tokenUsageCountedRequest(req.Method, t.attempt.path) ||
			tokenUsageCountedRequest(req.Method, req.URL.Path)) {
		started = time.Now()
		event = startAccountingAttempt(req.Context(), account, t.attempt.accountingWireModel(req, account))
	}
	response, err := t.base.RoundTrip(req)
	t.attempt.observeAccountingResponse(req, account, event, started, response, err)
	calibration.wrap(req, response, err)
	if recoveryState(req.Context()) == nil {
		return response, err
	}
	if err != nil {
		decision := recoveryDecision{Kind: recoveryUnknown, Scope: recoveryUnknownScope, Action: recoveryPass, Evidence: "transport_error"}
		noteRecoveryOutcome(req.Context(), decision)
		return response, err
	}
	a := t.attempt
	mode := a.currentAuthMode()
	decision, inspectErr := inspectProviderFailure(account.Provider, mode, a.poolModel, response)
	if inspectErr != nil {
		decision = recoveryDecision{Kind: recoveryUnknown, Scope: recoveryUnknownScope, Action: recoveryPass, Evidence: "error_body_unreadable"}
	}
	noteRecoveryOutcome(req.Context(), decision)
	return response, err
}
