package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"
)

const v2ReceiptProofHeader = "X-Subrouter-Receipt-Proof"

type v2ReceiptData struct {
	piAccounting
	Model      string           `json:"model"`
	State      string           `json:"state"`
	StartedAt  time.Time        `json:"started_at"`
	FinishedAt *time.Time       `json:"finished_at"`
	Tokens     *v2ReceiptTokens `json:"tokens"`
}

type v2ReceiptTokens struct {
	Input       *int64 `json:"input"`
	Output      *int64 `json:"output"`
	CachedInput *int64 `json:"cached_input"`
}

type v2ReceiptWriter struct {
	http.ResponseWriter
	ctx       context.Context
	store     *v2ReceiptStore
	lease     *os.File
	proofHash string
	receipt   v2ReceiptData
}

func (w *v2ReceiptWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func v2ReceiptHash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func (s Server) v2ReceiptPrincipal(r *http.Request) string {
	if access, ok := r.Context().Value(v2TenantContext{}).(v2Access); ok {
		return v2ReceiptHash("tenant\x00" + access.id + "\x00" + access.key.Hash)
	}
	return v2ReceiptHash("global\x00" + strings.TrimSpace(s.LocalProxyToken))
}

func (s Server) beginV2Receipt(w http.ResponseWriter, r *http.Request, model string) http.ResponseWriter {
	if s.v2Receipts == nil || model == "" || len(model) > 256 || w.Header().Get("X-Subrouter-Request-ID") == "" {
		return w
	}
	proof := rand.Text()
	tracking := &v2ReceiptWriter{
		ResponseWriter: w,
		ctx:            r.Context(),
		store:          s.v2Receipts,
		proofHash:      v2ReceiptHash(proof),
		receipt: v2ReceiptData{
			piAccounting: piResponseAccounting(w, "", "unknown"),
			Model:        model,
			State:        "pending",
			StartedAt:    s.v2Receipts.now().UTC(),
		},
	}
	lease, reserved := s.v2Receipts.reserve(v2ReceiptRow{Receipt: tracking.receipt, Caller: s.v2ReceiptPrincipal(r), Proof: tracking.proofHash})
	if !reserved {
		return w
	}
	tracking.lease = lease
	w.Header().Set(v2ReceiptProofHeader, proof)
	return tracking
}

func (s Server) v2Receipt(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	id, proof := r.PathValue("request_id"), r.Header.Get(v2ReceiptProofHeader)
	if s.v2Receipts != nil && id != "" && len(id) <= 80 && len(proof) >= 20 && len(proof) <= 80 {
		if receipt, found := s.v2Receipts.lookup(id, s.v2ReceiptPrincipal(r), v2ReceiptHash(proof)); found {
			if receipt.State == "pending" {
				w.Header().Set("Retry-After", "1")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				writeJSON(w, map[string]string{"state": "pending", "request_id": receipt.RequestID})
				return
			}
			writeJSON(w, receipt)
			return
		}
	}
	piError(w, "", http.StatusNotFound, "request_not_found", "Unknown request")
}

func finishV2Receipt(w http.ResponseWriter) {
	if receipt, ok := w.(*v2ReceiptWriter); ok && receipt.receipt.State == "pending" {
		accounting := piResponseAccounting(w, w.Header().Get("X-Subrouter-Account-ID"), "unknown")
		receipt.finish("interrupted", accounting, nil)
	}
}

func (w *v2ReceiptWriter) finish(state string, accounting piAccounting, usage *v2ResponseUsage) {
	if w.receipt.State != "pending" {
		return
	}
	if w.ctx.Err() != nil && state != "completed" {
		state = "cancelled"
	}
	if current := accountingRequestFrom(w.ctx); current != nil {
		current.mu.Lock()
		current.receiptState = state
		current.mu.Unlock()
	}
	finished := w.store.now().UTC()
	w.receipt.State, w.receipt.FinishedAt = state, &finished
	w.receipt.piAccounting = accounting
	if usage != nil {
		w.receipt.Tokens = usage.receiptTokens()
	}
	w.store.finish(w.proofHash, w.receipt)
	if w.lease != nil {
		_ = w.lease.Close()
	}
}

func observeV2Receipt(w http.ResponseWriter, state string, accounting piAccounting, usage *v2ResponseUsage) {
	if tracking, ok := w.(*v2ReceiptWriter); ok {
		tracking.finish(state, accounting, usage)
	}
}

type v2ResponseUsage struct {
	tokenUsageAccumulator
	input, output, cachedInput bool
	reportedModel              string
}

func (u *v2ResponseUsage) observe(payload []byte, eventType string) {
	if !bytes.Contains(payload, []byte(`"usage"`)) && !bytes.Contains(payload, []byte(`"usageMetadata"`)) {
		if u.modelHint == "" {
			u.modelHint = firstJSONStringField(payload, "model")
		}
		return
	}
	var event tokenUsageEvent
	if json.Unmarshal(payload, &event) != nil {
		return
	}
	if eventType == "" {
		eventType = event.Type
	}
	wire, model := event.usageAndModel()
	u.tokenUsageAccumulator.observe(eventType, wire, model)
	if wire != nil {
		if model != "" {
			u.reportedModel = model
		}
		u.input = u.input || wire.InputTokens != nil || wire.PromptTokens != nil || wire.PromptTokenCount != nil
		u.output = u.output || eventType != "message_start" && (wire.OutputTokens != nil || wire.CompletionTokens != nil || wire.CandidatesTokenCount != nil || wire.ThoughtsTokenCount != nil)
		u.cachedInput = u.cachedInput || wire.CachedContentTokenCount != nil || wire.CacheReadInputTokens != nil ||
			wire.InputTokensDetails != nil && wire.InputTokensDetails.CachedTokens != nil ||
			wire.PromptTokensDetails != nil && wire.PromptTokensDetails.CachedTokens != nil
	}
}

func (u *v2ResponseUsage) receiptTokens() *v2ReceiptTokens {
	observed, _, ok := u.result()
	if !ok {
		return nil
	}
	tokens := &v2ReceiptTokens{}
	if u.input {
		tokens.Input = new(max(0, observed.InputTokens))
	}
	if u.output {
		tokens.Output = new(max(0, observed.OutputTokens))
	}
	if u.cachedInput {
		tokens.CachedInput = new(max(0, observed.CachedInputTokens))
	}
	return tokens
}
