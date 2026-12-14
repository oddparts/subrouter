package proxy

import (
	"context"
	"crypto/rand"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"oddparts.dev/subrouter/internal/accounting"
	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/session"
)

type accountingScope struct{ pool, key string }
type accountingScopeKey struct{}
type accountingRequestKey struct{}

func withAccountingScope(ctx context.Context, tenant, key string) context.Context {
	return context.WithValue(ctx, accountingScopeKey{}, accountingScope{"tenant/" + tenant, key})
}

type accountingRequest struct {
	recorder     *accounting.Recorder
	ids          *v2Identities
	ref          *AccountRef
	static       []accounts.Account
	base         accounting.Event
	start        time.Time
	first        atomic.Int64
	counts       atomic.Int64
	attempts     atomic.Int64
	mu           sync.Mutex
	lastID       string
	lastAccount  string
	lastOutcome  string
	lastProvider string
	receiptState string
}

func withAccountingRequest(ctx context.Context, state *accountingRequest) context.Context {
	if state == nil {
		return ctx
	}
	return context.WithValue(ctx, accountingRequestKey{}, state)
}

func accountingRequestFrom(ctx context.Context) *accountingRequest {
	state, _ := ctx.Value(accountingRequestKey{}).(*accountingRequest)
	return state
}

func accountingTranscriptID(ctx context.Context) string {
	if state := accountingRequestFrom(ctx); state != nil {
		return state.base.RequestID
	}
	return nextTranscriptRequestID()
}

func accountingReference(ctx context.Context, namespace, value string) string {
	if state := accountingRequestFrom(ctx); state != nil {
		return state.recorder.Reference(state.base.PoolID, namespace, value)
	}
	return ""
}

var accountingModelPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/+~-]{0,255}$`)
var accountingTracePattern = regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-[0-9a-f]{2}$`)

func accountingModel(model string) string {
	if !accountingModelPattern.MatchString(model) {
		return ""
	}
	return model
}

func (s Server) newAccountingRequest(r *http.Request, id, protocol, model string) *accountingRequest {
	if s.Accounting == nil {
		return nil
	}
	scope, ok := r.Context().Value(accountingScopeKey{}).(accountingScope)
	if !ok {
		scope.pool = "default"
		if s.LocalProxyToken != "" {
			scope.key = "shared"
		}
	}
	if id == "" {
		id = rand.Text()
	}
	now := time.Now()
	state := &accountingRequest{recorder: s.Accounting, ids: s.v2IDs, ref: s.AccountRef, static: s.Accounts, start: now}
	e := accounting.Event{PoolID: scope.pool, KeyID: scope.key, RequestID: id, Protocol: protocol, RequestedModel: accountingModel(model)}
	e.ConnectionID, _ = r.Context().Value(accountingWebSocketConnection{}).(string)
	if value, kind := session.AccountingSession(r, s.MaxBodyBytes); value != "" {
		e.SessionRef = s.Accounting.Reference(e.PoolID, "session", value)
		if e.SessionRef != "" {
			e.SessionSource = kind
		}
	}
	if e.ConnectionID == "" {
		e.ClientRequestRef = s.Accounting.Reference(e.PoolID, "client_request", r.Header.Get("X-Client-Request-Id"))
	}
	if m := accountingTracePattern.FindStringSubmatch(r.Header.Get("Traceparent")); m != nil && strings.Trim(m[1], "0") != "" && strings.Trim(m[2], "0") != "" {
		e.TraceID, e.ParentSpanID = m[1], m[2]
	}
	state.base = e
	e.Type = "request.started"
	e.ObservedAt = now.UTC()
	state.recorder.Record(e)
	return state
}

func (s *accountingRequest) firstByte() {
	if s != nil {
		s.first.CompareAndSwap(0, max(1, time.Since(s.start).Nanoseconds()))
	}
}

func (s *accountingRequest) accountID(provider accounts.Provider, id string) string {
	if id == "" {
		return ""
	}
	a := accounts.Account{ID: id, Provider: accountProviderFor(provider)}
	if s.ref != nil {
		if cur, ok := s.ref.knownCredentialSnapshot(a.Provider, id); ok {
			a = cur
		}
	}
	for _, candidate := range s.static {
		if candidate.ID == id && accountProviderFor(accountProviderOrCodex(candidate)) == a.Provider {
			a = candidate
			break
		}
	}
	public, err := s.ids.id(a)
	if err != nil {
		return ""
	}
	return public
}

func startAccountingAttempt(ctx context.Context, a accounts.Account, model string, reason ...string) accounting.Event {
	s := accountingRequestFrom(ctx)
	if s == nil {
		return accounting.Event{}
	}
	e := s.base
	e.Type = "attempt.started"
	e.AttemptID = rand.Text()
	e.Attempt = int(s.attempts.Add(1))
	provider := accountProviderOrCodex(a)
	e.Provider = string(accountProviderFor(provider))
	e.AccountID = s.accountID(provider, a.ID)
	e.Model = accountingModel(model)
	s.mu.Lock()
	if e.Attempt > 1 {
		e.Reason = "retry"
		if s.lastAccount != "" && s.lastAccount != e.AccountID {
			e.Reason = "failover"
		}
	}
	if len(reason) > 0 && reason[0] != "" {
		e.Reason = reason[0]
	}
	s.lastID, s.lastAccount, s.lastProvider, s.lastOutcome = e.AttemptID, e.AccountID, e.Provider, ""
	s.mu.Unlock()
	s.recorder.Record(e)
	return e
}

func finishAccountingAttempt(ctx context.Context, e accounting.Event) {
	s := accountingRequestFrom(ctx)
	if s == nil || e.AttemptID == "" {
		return
	}
	e.Type = "attempt.finished"
	e.Model = accountingModel(e.Model)
	s.mu.Lock()
	if e.AttemptID == s.lastID {
		s.lastOutcome = e.Outcome
	}
	s.mu.Unlock()
	s.recorder.Record(e)
}

func (s *accountingRequest) counted(attemptID, provider, account, model string, now time.Time, ok bool) {
	e := s.base
	e.Type = "call.counted"
	e.ObservedAt = now.UTC()
	e.BucketStart = now.UTC().Truncate(time.Hour)
	e.CountRule = "token_usage.requests.v1"
	e.AttemptID = attemptID
	e.AccountID = s.accountID(accounts.Provider(provider), account)
	e.Provider = provider
	e.Model = accountingModel(model)
	e.MissingUsage = !ok
	s.counts.Add(1)
	s.recorder.Record(e)
}

func (s *accountingRequest) finish(status int, outcome string) {
	if s == nil {
		return
	}
	e := s.base
	e.Type = "request.finished"
	e.Status = status
	elapsed := time.Since(s.start).Milliseconds()
	e.DurationMS = &elapsed
	if ns := s.first.Load(); ns > 0 {
		ms := time.Duration(ns).Milliseconds()
		e.TTFBMS = &ms
	}
	e.Counts = int(s.counts.Load())
	s.mu.Lock()
	e.AttemptID, e.AccountID, e.Provider = s.lastID, s.lastAccount, s.lastProvider
	if outcome == "" {
		switch {
		case s.receiptState == "interrupted" || s.receiptState == "cancelled":
			outcome = s.receiptState
		case s.receiptState == "failed" && e.AttemptID != "":
			outcome = "error"
		case status >= 400 && s.attempts.Load() == 0:
			outcome = "rejected"
		case status >= 400:
			outcome = "error"
		case s.lastOutcome != "":
			outcome = s.lastOutcome
		default:
			outcome = "unknown"
		}
	}
	s.mu.Unlock()
	e.Outcome = outcome
	s.recorder.Record(e)
}

type accountingWriter struct {
	http.ResponseWriter
	state  *accountingRequest
	status int
	failed bool
}

func (w *accountingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *accountingWriter) WriteHeader(status int) {
	if status >= 200 && w.status == 0 {
		w.status = status
		w.Header().Set("X-Subrouter-Request-ID", w.state.base.RequestID)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *accountingWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(b)
	if n > 0 {
		w.state.firstByte()
	}
	if err != nil {
		w.failed = true
	}
	return n, err
}

func (w *accountingWriter) Flush() { _ = w.FlushError() }

func (w *accountingWriter) FlushError() error {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err != nil && err != http.ErrNotSupported {
		w.failed = true
	}
	return err
}

func (s Server) beginAccountingHTTP(w http.ResponseWriter, r *http.Request, protocol string) (http.ResponseWriter, *http.Request, func()) {
	if s.Accounting == nil || r.Method != http.MethodPost || accountingRequestFrom(r.Context()) != nil {
		return w, r, func() {}
	}
	path := strings.TrimPrefix(r.URL.Path, v2Base)
	model, _, google := googleOperation(path)
	if google || strings.HasSuffix(path, ":generateContent") || strings.HasSuffix(path, ":streamGenerateContent") {
		protocol = googleNativeAPI
	} else if !tokenUsageCountedRequest(r.Method, path) {
		return w, r, func() {}
	}
	if protocol == "" {
		switch {
		case strings.HasSuffix(path, "/messages"):
			protocol = claudeCodeAPIMessages
		case strings.HasSuffix(path, "/chat/completions"):
			protocol = claudeCodeAPIChat
		default:
			protocol = claudeCodeAPIResponses
		}
	}
	if !google {
		model = session.AccountingModel(r, s.MaxBodyBytes)
	}
	state := s.newAccountingRequest(r, w.Header().Get("X-Subrouter-Request-ID"), protocol, model)
	w.Header().Set("X-Subrouter-Request-ID", state.base.RequestID)
	writer := &accountingWriter{ResponseWriter: w, state: state}
	return writer, r.WithContext(withAccountingRequest(r.Context(), state)), func() {
		outcome := ""
		if writer.failed {
			outcome = "interrupted"
		} else if r.Context().Err() != nil {
			outcome = "cancelled"
		}
		state.finish(writer.status, outcome)
	}
}
