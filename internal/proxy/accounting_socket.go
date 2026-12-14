package proxy

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"oddparts.dev/subrouter/internal/accounting"
	"oddparts.dev/subrouter/internal/accounts"
)

type accountingWebSocketConnection struct{}

func (s Server) accountingWebSocketUpgrade(r *http.Request, headers http.Header) *http.Request {
	if s.Accounting == nil {
		return r
	}
	id := rand.Text()
	headers.Set("X-Subrouter-Connection-ID", id)
	return r.WithContext(context.WithValue(r.Context(), accountingWebSocketConnection{}, id))
}

type webSocketAccounting struct {
	server       *Server
	request      *http.Request
	account      accounts.Account
	model        string
	mu           sync.Mutex
	pending      []*webSocketAccountingTurn
	omitted      int
	clientClosed bool
	ambiguous    bool
}

type webSocketAccountingTurn struct {
	socket    *webSocketAccounting
	request   *accountingRequest
	ctx       context.Context
	model     string
	attempt   accounting.Event
	started   time.Time
	firstByte time.Time
	usage     accountingUsageEvidence
	observed  bool
	sending   bool
	finished  bool
}

func (s Server) newWebSocketAccounting(r *http.Request, account accounts.Account, model string) *webSocketAccounting {
	if s.Accounting == nil {
		return nil
	}
	return &webSocketAccounting{server: &s, request: r, account: account, model: model}
}

func (s *webSocketAccounting) begin(model, wireModel string) *webSocketAccountingTurn {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// An untracked suffix must drain before later replies can be attributed.
	if s.ambiguous || len(s.pending) >= defaultAdmissionQueue || s.omitted != 0 {
		return &webSocketAccountingTurn{socket: s}
	}
	request := s.server.newAccountingRequest(s.request, rand.Text(), "websocket", model)
	if wireModel == "" {
		wireModel = s.model
	}
	return &webSocketAccountingTurn{socket: s, request: request, ctx: withAccountingRequest(s.request.Context(), request), model: wireModel}
}

func (t *webSocketAccountingTurn) dispatch() {
	if t == nil {
		return
	}
	s := t.socket
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ambiguous {
		if t.request != nil {
			t.finish("unknown")
		}
		s.markGap()
		return
	}
	if t.request == nil {
		s.omitted++
		s.markGap()
		return
	}
	s.pending = append(s.pending, t)
	t.startAttempt("")
}

func (t *webSocketAccountingTurn) startAttempt(reason string) {
	t.started = time.Now()
	t.attempt = startAccountingAttempt(t.ctx, t.socket.account, t.model, reason)
	t.firstByte = time.Time{}
	t.usage = accountingUsageEvidence{}
	t.observed = false
	t.sending = true
}

func (t *webSocketAccountingTurn) reject(err error) {
	if t == nil {
		return
	}
	if t.request == nil {
		t.socket.mu.Lock()
		t.socket.markGap()
		t.socket.mu.Unlock()
		return
	}
	outcome := "rejected"
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		outcome = "cancelled"
	}
	t.finish(outcome)
}

func (t *webSocketAccountingTurn) writeFailed(ctx context.Context) {
	if t == nil || t.request == nil {
		return
	}
	t.socket.mu.Lock()
	defer t.socket.mu.Unlock()
	if t.attempt.AttemptID != "" || t.finished {
		return
	}
	outcome := "interrupted"
	if ctx.Err() != nil {
		outcome = "cancelled"
	}
	t.finish(outcome)
}

func (s *webSocketAccounting) observe(body []byte, failure codexFailureClass) bool {
	if s == nil {
		return false
	}
	now := time.Now()
	var event struct {
		Type       string          `json:"type"`
		Model      string          `json:"model"`
		Usage      *tokenUsageWire `json:"usage"`
		ResponseID string          `json:"response_id"`
		Response   struct {
			ID     string          `json:"id"`
			Model  string          `json:"model"`
			Status string          `json:"status"`
			Usage  *tokenUsageWire `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(body, &event) != nil {
		return false
	}
	kind := strings.ToLower(event.Type)
	if !strings.HasPrefix(kind, "response.") && kind != "error" && failure == codexFailureNone {
		return false
	}
	outcome, reason := webSocketTerminalOutcome(kind, event.Response.Status, failure)
	if failure == codexFailureServer && !codexCapacityFailureJSON(body) {
		reason = "upstream_error"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 || !s.pending[0].sending {
		return false
	}
	t := s.pending[0]
	responseID := event.Response.ID
	if responseID == "" {
		responseID = event.ResponseID
	}
	if reference := accountingReference(t.ctx, "provider_response", responseID); reference != "" {
		if t.attempt.ProviderResponseRef != "" && t.attempt.ProviderResponseRef != reference {
			s.abandonAmbiguousTurns()
			return false
		}
		t.attempt.ProviderResponseRef = reference
	}
	if t.firstByte.IsZero() {
		t.firstByte = now
	}
	model := event.Response.Model
	if model == "" {
		model = event.Model
	}
	if model != "" {
		t.attempt.Model = model
	}
	usage := event.Response.Usage
	if usage == nil {
		usage = event.Usage
	}
	t.usage.observeUsage(kind, usage)
	if outcome != "" {
		t.finishAttempt(outcome, reason, true)
	}
	return true
}

func webSocketTerminalOutcome(kind, status string, failure codexFailureClass) (outcome, reason string) {
	switch failure {
	case codexFailureClient:
		return "error", "invalid_request"
	case codexFailureQuota:
		return "error", "usage_limit"
	case codexFailureThrottle:
		return "error", "rate_limit"
	case codexFailureServer:
		return "error", "capacity"
	}
	switch kind {
	case "response.completed", "response.done":
		switch status {
		case "failed", "incomplete":
			return "error", status
		case "cancelled", "canceled":
			return "cancelled", "cancelled"
		default:
			return "success", ""
		}
	case "response.failed", "error":
		return "error", "upstream_error"
	case "response.incomplete":
		return "error", "incomplete"
	default:
		return "", ""
	}
}

func (t *webSocketAccountingTurn) finishAttempt(outcome, reason string, complete bool) {
	if !t.sending {
		return
	}
	t.sending = false
	event := t.attempt
	event.Outcome, event.Reason, event.Complete = outcome, reason, &complete
	event.Usage = t.usage.usage()
	event.MissingUsage = event.Usage == nil || event.Usage.Input == nil || event.Usage.Output == nil
	event.Cost = &accounting.Cost{Kind: "unknown", Debits: []accounting.Debit{}}
	event.ObservedAt = time.Now().UTC()
	duration := event.ObservedAt.Sub(t.started).Milliseconds()
	event.DurationMS = &duration
	if !t.firstByte.IsZero() {
		latency := t.firstByte.Sub(t.started).Milliseconds()
		event.TTFBMS = &latency
	}
	finishAccountingAttempt(t.ctx, event)
	t.attempt.Outcome, t.attempt.Reason = outcome, reason
	t.observed = complete
}

func (t *webSocketAccountingTurn) finish(outcome string) {
	if !t.finished {
		t.finished = true
		t.request.finish(0, outcome)
	}
}

func (s *webSocketAccounting) count() (*accountingRequest, string) {
	if s == nil {
		return nil, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return nil, ""
	}
	t := s.pending[0]
	return t.request, t.attempt.AttemptID
}

func (s *webSocketAccounting) firstByte() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) != 0 {
		s.pending[0].request.firstByte()
	}
}

func (s *webSocketAccounting) complete(delivered bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		if s.omitted > 0 {
			s.omitted--
		}
		return
	}
	t := s.pending[0]
	s.pending[0] = nil
	s.pending = s.pending[1:]
	outcome := t.attempt.Outcome
	if !delivered || outcome == "" {
		outcome = "interrupted"
	}
	t.finishAttempt(outcome, "transport", false)
	t.finish(outcome)
}

func (s *webSocketAccounting) prepareRetry() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return ""
	}
	t := s.pending[0]
	t.finishAttempt("interrupted", "transport", false)
	return t.attempt.Reason
}

func (s *webSocketAccounting) retry(reason string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A replay goes behind any other sends. Native replies cannot name the original turn.
	if len(s.pending) > 1 || len(s.pending) == 1 && s.omitted > 0 {
		s.abandonAmbiguousTurns()
	}
	if len(s.pending) != 0 && !s.pending[0].finished {
		s.pending[0].startAttempt(reason)
	}
}

func (s *webSocketAccounting) abandonAmbiguousTurns() {
	s.ambiguous = true
	for _, turn := range s.pending {
		turn.attempt.ProviderResponseRef = ""
		turn.finishAttempt("unknown", "websocket_reply_order", false)
		turn.finish("unknown")
		s.markGap()
	}
	s.pending = nil
	s.omitted = 0
}

func (s *webSocketAccounting) markGap() {
	if journal := s.server.Accounting.Journal; journal != nil {
		reason := "websocket_pending_limit"
		if s.ambiguous {
			reason = "websocket_reply_order"
		}
		journal.MarkGap(s.server.AccountingPool, time.Now(), reason)
	}
}

func (s *webSocketAccounting) noteClientError(err error) {
	var closeErr *websocket.CloseError
	if s == nil || !errors.As(err, &closeErr) {
		return
	}
	s.mu.Lock()
	s.clientClosed = true
	s.mu.Unlock()
}

func (s *webSocketAccounting) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, turn := range s.pending {
		outcome := "interrupted"
		if s.clientClosed || s.request.Context().Err() != nil {
			outcome = "cancelled"
		} else if turn.observed && turn.attempt.Outcome == "error" {
			outcome = "error"
		}
		turn.finishAttempt(outcome, "transport", false)
		turn.finish(outcome)
	}
	s.pending = nil
}
