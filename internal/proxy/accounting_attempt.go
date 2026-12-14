package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"oddparts.dev/subrouter/internal/accounting"
	"oddparts.dev/subrouter/internal/accounts"
)

type accountingResponseAttemptKey struct{}

func accountingResponseAttemptID(response *http.Response) string {
	if response == nil || response.Request == nil {
		return ""
	}
	id, _ := response.Request.Context().Value(accountingResponseAttemptKey{}).(string)
	return id
}

func (a *upstreamAttempt) accountingWireModel(req *http.Request, account accounts.Account) string {
	if model, _, ok := googleOperation("/c/google" + req.URL.Path); ok {
		return model
	}
	if allowed, ok := req.Context().Value(piEligibilityKey{}).(piEligibility); ok {
		if model := allowed[piAccountIdentity(account)].model; model != "" {
			return model
		}
	}
	return a.requestModel
}

func (a *upstreamAttempt) observeAccountingResponse(req *http.Request, account accounts.Account, event accounting.Event, started time.Time, response *http.Response, err error) {
	if event.AttemptID == "" {
		return
	}
	ctx := req.Context()
	event.Reason = ""
	event.Cost = &accounting.Cost{Kind: "unknown", Debits: []accounting.Debit{}}
	event.MissingUsage = true
	finish := func() {
		duration := time.Since(started).Milliseconds()
		event.DurationMS = &duration
		finishAccountingAttempt(ctx, event)
	}
	if err != nil || response == nil {
		event.Outcome, event.Reason = accountingTransportOutcome(ctx, err)
		complete := false
		event.Complete = &complete
		finish()
		return
	}
	ttfb := time.Since(started).Milliseconds()
	event.TTFBMS = &ttfb
	event.Status = response.StatusCode
	event.ProviderRequestRef = accountingReference(ctx, "provider_request", accountingProviderRequestID(response.Header))
	sent := response.Request
	if sent == nil {
		sent = req
	}
	response.Request = sent.WithContext(context.WithValue(sent.Context(), accountingResponseAttemptKey{}, event.AttemptID))
	event.Outcome, event.Reason = accountingHTTPOutcome(response.StatusCode, response.Header)
	contentType := response.Header.Get("Content-Type")
	if response.Body == nil || response.Body == http.NoBody {
		complete := !strings.Contains(strings.ToLower(contentType), "text/event-stream")
		if !complete && event.Outcome == "success" {
			event.Outcome, event.Reason = accountingInterruptedOutcome(ctx, nil)
		}
		event.Complete = &complete
		finish()
		return
	}
	openRouter := account.Provider == accounts.ProviderOpenRouter &&
		officialOpenRouterUsageURL(req.URL) && officialOpenRouterUsageURL(sent.URL)
	scanLimit := tokenUsageLineKeepBytes
	if openRouter {
		scanLimit = tokenUsageWholeLineBytes
	}
	body := &accountingAttemptBody{
		ReadCloser: response.Body,
		scanner:    newTokenUsageScannerWithLimit(contentType, scanLimit),
		evidence:   accountingUsageEvidence{openRouter: openRouter},
	}
	body.scanner.acc.trackCompletion = true
	body.scanner.acc.accounting = &body.evidence
	body.record = func(err error) {
		tokens, _, _ := body.scanner.Finish()
		model := accountingModel(body.evidence.model)
		if model != "" {
			event.Model = model
		}
		event.ProviderResponseRef = accountingReference(ctx, "provider_response", body.evidence.responseID)
		event.Usage = body.evidence.usage()
		event.MissingUsage = event.Usage == nil || event.Usage.Input == nil || event.Usage.Output == nil
		terminal := body.scanner.terminal || body.evidence.terminal
		complete := err == io.EOF && (!body.scanner.sse || body.evidence.finishReason) || terminal
		event.Complete = &complete
		if event.Outcome == "success" {
			switch {
			case body.evidence.failed:
				event.Outcome, event.Reason = "error", "upstream"
			case !complete:
				event.Outcome, event.Reason = accountingInterruptedOutcome(ctx, err)
			}
		}
		if amount := body.evidence.openRouterCredits; amount != "" {
			event.Cost = &accounting.Cost{Kind: "measured", Debits: []accounting.Debit{{
				WindowID: "credits", Unit: "credit", Source: "openrouter_usage", Amount: amount,
			}}}
		} else {
			a.estimateAccountingAttemptCost(account, &event, tokens, started, model != "" && body.scanner.acc.calibrationComplete() && complete)
		}
		finish()
	}
	response.Body = body
}

func accountingProviderRequestID(header http.Header) string {
	for _, name := range []string{"Request-Id", "X-Request-Id", "X-Goog-Request-Id", "X-DashScope-Request-Id"} {
		if id := strings.TrimSpace(header.Get(name)); id != "" {
			return id
		}
	}
	return ""
}

func accountingHTTPOutcome(status int, header http.Header) (outcome, reason string) {
	switch {
	case status >= 200 && status < 300:
		return "success", ""
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "error", "auth"
	case status == http.StatusTooManyRequests && claudeResponseRejected(header):
		return "error", "quota"
	case status == http.StatusTooManyRequests:
		return "error", "rate_limited"
	case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		return "error", "timeout"
	case status == http.StatusServiceUnavailable || status == 529:
		return "error", "overload"
	default:
		return "error", "upstream"
	}
}

func accountingTransportOutcome(ctx context.Context, err error) (outcome, reason string) {
	switch {
	case errors.Is(err, context.Canceled), ctx.Err() == context.Canceled:
		return "cancelled", "context"
	case errors.Is(err, context.DeadlineExceeded), ctx.Err() == context.DeadlineExceeded:
		return "interrupted", "timeout"
	case err != nil:
		return "error", "transport"
	default:
		return "unknown", "transport"
	}
}

func accountingInterruptedOutcome(ctx context.Context, err error) (outcome, reason string) {
	outcome, reason = accountingTransportOutcome(ctx, err)
	if outcome == "cancelled" || reason == "timeout" {
		return outcome, reason
	}
	return "interrupted", "stream"
}

func (a *upstreamAttempt) estimateAccountingAttemptCost(account accounts.Account, event *accounting.Event, tokens tokenUsage, started time.Time, calibrated bool) {
	if a.server == nil || event.Usage == nil {
		return
	}
	if accountProviderOrCodex(account) == accounts.ProviderClaude && account.AuthMode == accounts.AuthModeAPIKey {
		if debit := accountingClaudeListDebit(event.Model, event.Usage); debit != nil {
			if event.Complete != nil && !*event.Complete {
				debit.Confidence = "lower_bound"
			}
			event.Cost = &accounting.Cost{Kind: "estimated", Debits: []accounting.Debit{*debit}}
		}
		return
	}
	if !calibrated || event.Outcome != "success" || a.server.v2Calibration == nil {
		return
	}
	for _, debit := range a.server.v2Calibration.estimate(account, event.Model, tokens, started) {
		event.Cost.Kind = "estimated"
		event.Cost.Debits = append(event.Cost.Debits, accounting.Debit{
			WindowID: debit.WindowID, Unit: debit.Unit, Amount: strconv.FormatFloat(debit.Amount, 'f', -1, 64),
			Source: debit.Source, RateRevision: debit.RateRevision, Samples: debit.Samples, Confidence: debit.Confidence,
		})
	}
}

func accountingClaudeListDebit(model string, usage *accounting.Usage) *accounting.Debit {
	price := claudeAPIListPrices(model)
	if price.input == 0 || usage.Input == nil || usage.Output == nil {
		return nil
	}
	read, write := int64Value(usage.Cached), int64Value(usage.CacheWrite)
	fiveMinutes, oneHour := int64Value(usage.CacheWrite5m), int64Value(usage.CacheWrite1h)
	if read+write > *usage.Input || fiveMinutes+oneHour > write ||
		usage.CacheWrite5m != nil && usage.CacheWrite1h != nil && fiveMinutes+oneHour != write {
		return nil
	}
	if usage.CacheWrite1h == nil && usage.CacheWrite5m != nil {
		oneHour = write - fiveMinutes
	}
	amount := claudeAPIListCostUSD(model, tokenUsage{
		InputTokens: *usage.Input, CachedInputTokens: read, CacheWriteInputTokens: write, OutputTokens: *usage.Output,
	})
	// The list schedule charges twice the input rate for one-hour writes.
	amount += float64(oneHour) * (2*price.input - price.cacheWrite) / 1_000_000
	debit := accounting.Debit{
		WindowID: "api_credit", Unit: "usd", Source: "price_schedule", RateRevision: "anthropic-list-v1",
		Amount: strings.TrimRight(strings.TrimRight(strconv.FormatFloat(amount, 'f', 8, 64), "0"), "."),
	}
	if usage.Cached == nil || usage.CacheWrite == nil ||
		write > 0 && usage.CacheWrite5m == nil && usage.CacheWrite1h == nil {
		debit.Confidence = "lower_bound"
	}
	return &debit
}

type accountingAttemptBody struct {
	io.ReadCloser
	mu       sync.Mutex
	scanner  *tokenUsageScanner
	evidence accountingUsageEvidence
	record   func(error)
}

func (b *accountingAttemptBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.record != nil {
		b.scanner.Write(p[:n])
		if err != nil {
			b.finish(err)
		}
	}
	return n, err
}

func (b *accountingAttemptBody) Close() error {
	err := b.ReadCloser.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.record != nil {
		b.finish(err)
	}
	return err
}

func (b *accountingAttemptBody) finish(err error) {
	b.record(err)
	b.record = nil
	b.scanner = nil
}
