package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/agents/googlemodel"
	"oddparts.dev/subrouter/session"
)

const googleRouteName = "google"
const googleNativeAPI = "google-generative-ai"

// Only internally constructed requests can address the Developer API key pool.
type geminiAPIRequest struct{}

func googleRoute(owner accounts.Provider) claudeCodeRoute {
	return claudeCodeRoute{Name: googleRouteName, API: claudeCodeAPIMessages, AccountProvider: owner}
}

func (m piModel) googlePool(provider accounts.Provider) piEligibility {
	out := piEligibility{}
	for key, b := range m.allowed {
		if b.provider == provider {
			out[key] = b
		}
	}
	return out
}

// A missing subscription catalog must never turn an existing model selection into a paid call.
func googleSourceModels(models []piModel, snapshot []accounts.AccountWithPolicy, paidFallback bool) []piModel {
	var sub, key bool
	for _, e := range snapshot {
		sub = sub || e.Account.Provider == accounts.ProviderAntigravity
		key = key || e.Account.Provider == accounts.ProviderGemini
	}
	if !sub || !key {
		return models
	}
	out := make([]piModel, 0, len(models))
	for _, m := range models {
		if m.route.Name != googleRouteName {
			out = append(out, m)
			continue
		}
		api := m.googlePool(accounts.ProviderGemini)
		oauth := m.googlePool(accounts.ProviderAntigravity)
		if len(api) > 0 {
			paid := m
			paid.allowed = api
			paid.ID += "-api"
			paid.Name += " (API key)"
			out = append(out, paid)
		}
		if len(oauth) > 0 {
			if !paidFallback {
				m.allowed = oauth
			} else if len(api) > 0 {
				pinned := m
				pinned.allowed = oauth
				pinned.ID += "-subscription"
				pinned.Name += " (subscription)"
				out = append(out, pinned)
			}
			out = append(out, m)
		}
	}
	return out
}

func (s Server) googleClaudeModels(r *http.Request) ([]json.RawMessage, bool, bool) {
	models, partial := s.piCatalog(r)
	var out []json.RawMessage
	for _, m := range models {
		if m.route.Name != googleRouteName {
			continue
		}
		alias := claudeCodeAlias(googleRouteName, m.ID)
		s.claudeCode.learn(alias, func(f *claudeCodeFacts) { f.Window = m.Context; f.Efforts = m.Thinking })
		row, _ := json.Marshal(map[string]any{"id": alias, "type": "model", "display_name": m.Name + " · Google", "description": "subrouter google", "created_at": "1970-01-01T00:00:00Z"})
		out = append(out, row)
	}
	return out, len(out) > 0 || !partial, !partial
}

func googleFailure(code int) *ccInnerResponse {
	return &ccInnerResponse{status: code, header: http.Header{}, body: io.NopCloser(strings.NewReader(`{"error":{"message":"Google model request failed"}}`))}
}

func (s Server) googleForward(r *http.Request, id, api string, raw []byte, h http.Header) *ccInnerResponse {
	resp, _ := s.googleDispatch(r, id, api, raw, h)
	return resp
}

func (s Server) googleDispatch(r *http.Request, id, api string, raw []byte, h http.Header) (*ccInnerResponse, bool) {
	models, partial := s.piCatalogForModel(r, id)
	for _, m := range models {
		if m.ID == id && m.route.Name == googleRouteName {
			return s.googleAttempt(r, m, api, raw, h)
		}
	}
	if partial {
		return googleFailure(http.StatusServiceUnavailable), false
	}
	return googleFailure(http.StatusNotFound), false
}

func (s Server) googleAttempt(r *http.Request, m piModel, api string, raw []byte, h http.Header) (*ccInnerResponse, bool) {
	var opts struct {
		Stream   bool
		Contents json.RawMessage
	}
	if json.Unmarshal(raw, &opts) != nil {
		return googleFailure(400), false
	}
	var err error
	reply := googleNativeReply
	switch api {
	case claudeCodeAPIMessages:
		raw, err = googlemodel.MessagesRequest(raw)
		reply = googlemodel.MessagesReply
	case claudeCodeAPIResponses:
		raw, err = googlemodel.ResponsesRequest(raw)
		reply = googlemodel.ResponsesReply
	case googleStreamAPI, "generateContent":
		if len(opts.Contents) == 0 {
			return googleFailure(400), false
		}
		opts.Stream = api == googleStreamAPI
	default:
		return googleFailure(400), false
	}
	if err != nil {
		return googleFailure(400), false
	}
	sub := m.googlePool(accounts.ProviderAntigravity)
	keys := m.googlePool(accounts.ProviderGemini)
	stream := opts.Stream
	var resp *ccInnerResponse
	if len(sub) > 0 {
		resp = s.googleSend(r, h, m.wireModel, raw, stream, true, sub)
		if len(keys) > 0 && s.GeminiPaidFallback && recoveryMaySwitchRoute(r) && recoveryBudgetAvailable(r.Context()) {
			decision, ok := recoveryOutcome(r.Context())
			if resp.status >= 400 && ok && decision.Kind == recoveryQuota && decision.allowsAlternate() {
				resp.readAll()
				resp = nil
			}
		}
	}
	subscription := resp != nil
	if resp == nil {
		if len(keys) == 0 {
			return googleFailure(503), false
		}
		resp = s.googleSend(r, h, m.wireModel, raw, stream, false, keys)
	}
	if resp.status >= 300 && resp.status < 400 {
		resp.close()
		return googleFailure(502), false
	}
	if resp.status < 200 || resp.status >= 300 || api == googleStreamAPI || api == "generateContent" {
		return resp, subscription
	}
	// The outer protocol writer owns cancellation, including when its client stops reading.
	reader, writer := io.Pipe()
	header := resp.header.Clone()
	header.Set("Content-Type", "application/json")
	if stream {
		header.Set("Content-Type", "text/event-stream")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer resp.close()
		dst := &ccPipeWriter{pipe: writer, header: header.Clone(), ready: make(chan struct{})}
		err := reply(dst, m.ID, stream, googleChunks(resp.body, stream, subscription))
		_ = writer.CloseWithError(err)
	}()
	return &ccInnerResponse{status: 200, header: header, body: reader, cancel: resp.cancel, done: done, estimateV2Cost: resp.estimateV2Cost, v2PriceSchedule: resp.v2PriceSchedule}, subscription
}

func (s Server) googleSend(r *http.Request, h http.Header, model string, raw []byte, stream, sub bool, allowed piEligibility) *ccInnerResponse {
	op := "generateContent"
	if stream {
		op = "streamGenerateContent?alt=sse"
	}
	provider := accounts.ProviderGemini
	path := "/v1beta/models/" + model + ":" + op
	ctx := context.WithValue(r.Context(), piEligibilityKey{}, allowed)
	headers := h.Clone()
	headers.Del("Anthropic-Beta")
	headers.Del("Anthropic-Version")
	headers.Set("Content-Type", "application/json")
	headers.Set("X-Subrouter-Model", model)
	if client := NormalizeClientName(r.Header.Get(ClientNameHeader)); client != "" {
		headers.Set(ClientNameHeader, client)
	}
	if sub {
		provider = accounts.ProviderAntigravity
		path = "/antigravity/v1internal:" + op
		raw, _ = json.Marshal(struct {
			Model   string          `json:"model"`
			Request json.RawMessage `json:"request"`
		}{model, raw})
	} else {
		ctx = context.WithValue(ctx, geminiAPIRequest{}, true)
	}
	clearRecoveryOutcome(ctx)
	return s.providerRequest(r.WithContext(ctx), googleRoute(provider), http.MethodPost, path, headers, raw)
}

const (
	googleModelsPath = "/c/google/v1beta/models"
	googleStreamAPI  = "streamGenerateContent"
)

func googleOperation(path string) (string, string, bool) {
	suffix, ok := strings.CutPrefix(path, googleModelsPath+"/")
	id, op, _ := strings.Cut(suffix, ":")
	return id, op, ok && googleModelIDPattern.MatchString(id) && (op == googleStreamAPI || op == "generateContent")
}

func (s Server) googleModels(w http.ResponseWriter, r *http.Request, codex bool) {
	models, partial := s.piCatalog(r)
	rows := []map[string]any{}
	for _, m := range models {
		if m.route.Name != googleRouteName {
			continue
		}
		if codex {
			rows = append(rows, map[string]any{
				"slug": m.ID, "display_name": m.Name, "description": m.Name, "visibility": "list",
				"supported_in_api": true, "context_window": m.Context, "max_output_tokens": m.Output,
				"supported_reasoning_levels": []string{}, "base_instructions": "", "default_reasoning_level": nil,
				"priority": 0, "shell_type": "default", "supports_reasoning_summaries": false,
				"support_verbosity": false, "supports_parallel_tool_calls": true,
				"truncation_policy": map[string]any{"mode": "tokens", "limit": 10000},
			})
		} else {
			row := map[string]any{"name": "models/" + m.ID, "displayName": m.Name, "supportedGenerationMethods": []string{"generateContent"}}
			if m.Context > 0 {
				row["inputTokenLimit"] = m.Context
			}
			if m.Output > 0 {
				row["outputTokenLimit"] = m.Output
			}
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 && partial {
		piError(w, "", 503, "catalog_unavailable", "Model discovery incomplete")
		return
	}
	writeJSON(w, map[string]any{"models": rows})
}

func (s Server) googleResponses(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, claudeCodeMaxBody+1))
	var in struct{ Model string }
	if err != nil || len(raw) > claudeCodeMaxBody || json.Unmarshal(raw, &in) != nil || in.Model == "" {
		piError(w, claudeCodeAPIResponses, 400, "invalid_request_error", "Expected a response request")
		return
	}
	s.googleGenerate(w, r, in.Model, claudeCodeAPIResponses, raw)
}

func (s Server) googleGenerate(w http.ResponseWriter, r *http.Request, id, api string, raw []byte) {
	if provider := r.PathValue("provider"); provider != "" {
		r = r.WithContext(context.WithValue(r.Context(), v2PlacementScope{}, provider))
	}
	w = s.beginV2Receipt(w, r, id)
	defer finishV2Receipt(w)
	attempts := replayablePostMaxAttempts
	if subrouterNoRetryRequest(r) {
		attempts = 1
	}
	r = r.WithContext(withRecoveryBudget(r.Context(), attempts))
	h := claudeCodeInnerHeader(r, googleRoute(accounts.ProviderAntigravity))
	h.Set("X-Subrouter-Session", session.ExtractID(r, s.MaxBodyBytes))
	resp, subscription := s.googleDispatch(r, id, api, raw, h)
	if !recoveryState(r.Context()).started.Load() && resp.status >= 400 {
		resp.header.Set("X-Subrouter-No-Dispatch", "1")
	}
	if api == claudeCodeAPIResponses || api == claudeCodeAPIMessages || resp.status >= 400 {
		piReply(w, api, resp)
		return
	}
	defer resp.close()
	accounting := piResponseAccounting(w, resp.header.Get("X-Subrouter-Account-ID"), "unknown")
	stream := api == googleStreamAPI
	next := googleChunks(resp.body, stream, subscription)
	var usage v2ResponseUsage
	read := func() ([]byte, error) {
		chunk, err := next()
		if err == nil {
			usage.observe(chunk, "")
		}
		return chunk, err
	}
	if err := googleNativeReply(w, id, stream, read); err != nil {
		observeV2Receipt(w, "interrupted", accounting, &usage)
		if stream {
			panic(http.ErrAbortHandler)
		}
		piWriteError(w, "", http.StatusBadGateway, "api_error", "Invalid Google response", accounting, &usage)
		return
	}
	observeV2Receipt(w, "completed", accounting, &usage)
}
