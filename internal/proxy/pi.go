package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/session"
)

func v2Selector(r *http.Request) bool {
	if _, present, _ := session.ExtractAccountIDWithPresence(r); present {
		return true
	}
	for _, k := range []string{"X-Subrouter-Preferred-Account-ID", "X-Subrouter-Provider", "X-Subrouter-Model", "X-Model", "X-Subrouter-OpenAI", retiredAzureCodexSelector} {
		if r.Header.Get(k) != "" {
			return true
		}
	}
	q := r.URL.Query()
	return q.Has("model") || q.Has("provider") || q.Has("account") || q.Has("account_id")
}

func (s Server) v2Native(w http.ResponseWriter, r *http.Request) {
	op := v2Patterns[r.Pattern]
	path, api := op.path, op.api
	if r.PathValue("provider") != "" {
		scope, found, err := s.v2ProviderForRequest(r)
		if err != nil {
			piError(w, api, 503, "catalog_unavailable", "Provider unavailable")
			return
		}
		if !found {
			piError(w, api, 404, "provider_not_found", "Unknown provider")
			return
		}
		selected, valid := v2CatalogAPI(r)
		if !valid || selected != "" && !slices.Contains(scope.Protocols, selected) {
			piError(w, api, 400, "unsupported_protocol", "Unsupported provider protocol")
			return
		}
	}
	if v2Selector(r) {
		piError(w, api, 400, "unsupported_selector", "Select the model in the request body")
		return
	}
	r, finish, ok := s.beginClaudeCodeRequest(w, r)
	if !ok {
		return
	}
	defer finish()
	switch path {
	case googleModelsPath, "/c/openai/models":
		s.googleModels(w, r, path == "/c/openai/models")
		return
	case googleModelsPath + "/{operation}":
		id, op, valid := googleOperation(strings.TrimPrefix(r.URL.Path, v2Base))
		if !valid {
			v2Unknown(w, r)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, claudeCodeMaxBody+1))
		if err != nil || len(raw) > claudeCodeMaxBody {
			piError(w, "", 413, "request_too_large", "Invalid request size")
			return
		}
		s.googleGenerate(w, r, id, op, raw)
		return
	case "/c/openai/responses":
		if r.Method == http.MethodGet {
			if !websocket.IsWebSocketUpgrade(r) {
				piError(w, api, 400, "invalid_request_error", "Expected WebSocket upgrade")
				return
			}
			s.googleWebSocket(w, r)
			return
		}
	}
	if r.Method == "GET" {
		s.v2Discovery(w, r, path == "/usage")
		return
	}
	if api == "" {
		piError(w, "", 404, "not_found_error", "Unknown operation")
		return
	}
	s.v2Inference(w, r, api)
}

func (s Server) v2Inference(w http.ResponseWriter, r *http.Request, api string) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, claudeCodeMaxBody+1))
	var payload map[string]json.RawMessage
	var id string
	if len(raw) > claudeCodeMaxBody {
		piError(w, api, 413, "request_too_large", "Request too large")
		return
	}
	if err != nil || json.Unmarshal(raw, &payload) != nil || json.Unmarshal(payload["model"], &id) != nil || id == "" {
		piError(w, api, 400, "invalid_request_error", "Expected a JSON request with a model")
		return
	}
	models, partial := s.piCatalogForModel(r, id)
	id = s.v2Names.resolve(id)
	for _, m := range models {
		if m.ID != id {
			continue
		}
		if m.route.Name == googleRouteName && (api == claudeCodeAPIMessages || api == claudeCodeAPIResponses) && !strings.HasSuffix(r.URL.Path, "/count_tokens") && !strings.HasSuffix(r.URL.Path, "/compact") {
			s.googleGenerate(w, r, id, api, raw)
			return
		}
		if m.API != api {
			piError(w, api, 400, "unsupported_protocol", "Use "+m.API+" for this model")
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/count_tokens"):
			if !slices.Contains(m.Operations, "count_tokens") {
				piError(w, api, 400, "unsupported_operation", "Token counting unavailable")
				return
			}
			m.route.MessagesPath += "/count_tokens"
		case strings.HasSuffix(r.URL.Path, "/compact"):
			if !slices.Contains(m.Operations, "compact") {
				piError(w, api, 400, "unsupported_operation", "Compaction unavailable")
				return
			}
			m.route.MessagesPath += "/compact"
		default:
			w = s.beginV2Receipt(w, r, m.ID)
			defer finishV2Receipt(w)
		}
		maxAttempts := replayablePostMaxAttempts
		if subrouterNoRetryRequest(r) {
			maxAttempts = 1
		}
		r = r.WithContext(withRecoveryBudget(r.Context(), maxAttempts))
		payload["model"], _ = json.Marshal(m.wireModel)
		resp := s.piAttempt(r, m, payload)
		if !recoveryState(r.Context()).started.Load() && resp.status >= 400 {
			resp.header.Del("X-Subrouter-Account-ID")
			resp.header.Set("X-Subrouter-No-Dispatch", "1")
		}
		piReply(w, api, resp)
		return
	}
	if partial {
		piError(w, api, 503, "catalog_unavailable", "Model discovery incomplete")
		return
	}
	piError(w, api, 404, "model_not_found", "Unknown model")
}

func (s Server) piAttempt(r *http.Request, t piModel, payload map[string]json.RawMessage) *ccInnerResponse {
	if provider := r.PathValue("provider"); provider != "" {
		r = r.WithContext(context.WithValue(r.Context(), v2PlacementScope{}, provider))
	}
	r = claudeCodeBackendRequest(r.WithContext(context.WithValue(r.Context(), piEligibilityKey{}, t.allowed)), t.route)
	h := claudeCodeInnerHeader(r, t.route)
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "text/event-stream, application/json")
	h.Set("X-Subrouter-Session", r.Header.Get("X-Subrouter-Session"))
	path := t.route.MessagesPath
	if t.route.API == claudeCodeAPIMessages {
		if h.Get("Anthropic-Version") == "" {
			h.Set("Anthropic-Version", "2023-06-01")
		}
		if beta := r.Header.Values("Anthropic-Beta"); len(beta) > 0 {
			h["Anthropic-Beta"] = slices.Clone(beta)
		}
		if r.URL.Query().Get("beta") == "true" {
			path += "?beta=true"
		}
	}
	if t.route.Codex {
		h.Set("User-Agent", "codex_cli_rs/"+piCodexVersion)
	}
	send := func() *ccInnerResponse {
		attempt := r
		if len(t.Aliases) > 0 {
			alternatives := map[string][]byte{}
			for _, binding := range t.allowed {
				if binding.model != t.wireModel && alternatives[binding.model] == nil {
					payload["model"], _ = json.Marshal(binding.model)
					alternatives[binding.model], _ = json.Marshal(payload)
				}
			}
			payload["model"], _ = json.Marshal(t.wireModel)
			attempt = r.WithContext(context.WithValue(r.Context(), v2AlternateBodies{}, alternatives))
		}
		body, _ := json.Marshal(payload)
		return s.providerRequest(attempt, t.route, http.MethodPost, path, h.Clone(), body)
	}
	resp := send()
	if resp.status != 400 || subrouterNoRetryRequest(r) || !recoveryBudgetAvailable(r.Context()) {
		return resp
	}
	raw := resp.readAll()
	if t.route.Codex && codexEncryptedContentRejected(raw) && piStripEncryptedReasoning(payload) ||
		t.route.API == claudeCodeAPIMessages && piRejectedSignature(raw) && piStripThinking(payload) {
		return send()
	}
	resp.body = io.NopCloser(bytes.NewReader(raw))
	return resp
}

func piStripThinking(payload map[string]json.RawMessage) bool {
	var messages []map[string]json.RawMessage
	if json.Unmarshal(payload["messages"], &messages) != nil {
		return false
	}
	changed := false
	for _, m := range messages {
		if string(m["role"]) != `"assistant"` {
			continue
		}
		var parts []map[string]json.RawMessage
		if json.Unmarshal(m["content"], &parts) != nil {
			continue
		}
		kept := slices.DeleteFunc(parts, func(p map[string]json.RawMessage) bool {
			return string(p["type"]) == `"thinking"` || string(p["type"]) == `"redacted_thinking"`
		})
		if len(kept) != len(parts) {
			m["content"], _ = json.Marshal(kept)
			changed = true
		}
	}
	if changed {
		payload["messages"], _ = json.Marshal(messages)
	}
	return changed
}

func (s Server) v2Discovery(w http.ResponseWriter, r *http.Request, usageOnly bool) {
	var models []piModel
	var partial bool
	requestedID := r.PathValue("id")
	snapshot := usageOnly && (r.URL.Query().Get("snapshot") == "1" || !s.v2Allowed(r, v2Route{permission: "pool"}))
	if ref := s.AccountRef; !snapshot && r.PathValue("provider") == "" && ref != nil && ref.store.Dir != "" {
		ctx, cancel := context.WithTimeout(r.Context(), claudeCodeFetchDeadline)
		ref.UsageStatuses(ctx)
		cancel()
	}
	switch {
	case snapshot:
		models, partial = s.piCachedCatalog(r)
	case requestedID == "":
		models, partial = s.piCatalog(r)
	default:
		models, partial = s.piCatalogForModel(r, requestedID)
	}
	items, _, err := s.accountPolicySnapshotContext(r.Context())
	if err != nil {
		piError(w, "", 503, "api_error", "Cannot read account policy")
		return
	}
	now := time.Now().UTC()
	usage, err := s.piUsage(items, models, now)
	if err != nil {
		piError(w, "", 503, "api_error", "Cannot read usage")
		return
	}
	if usageOnly {
		v2Snapshot(w, r, map[string]any{"partial": partial || piUsagePartial(usage), "accounts": usage}, now)
		return
	}
	id := s.v2Names.resolve(requestedID)
	var metadata map[string]metadataShard
	if s.ModelMetadata != nil {
		metadata = s.ModelMetadata.snapshot(now)
	}
	rows := make([]piModel, 0, len(models))
	for _, m := range models {
		if requestedID != "" && id != m.ID {
			continue
		}
		m.Quota = m.quota(usage)
		if len(metadata) > 0 {
			m.applyPublishedMetadata(metadata)
		}
		if requestedID != "" {
			v2Snapshot(w, r, m, time.Time{})
			return
		}
		rows = append(rows, m)
	}
	if requestedID != "" {
		if partial {
			piError(w, "", 503, "catalog_unavailable", "Model discovery incomplete")
			return
		}
		piError(w, "", 404, "model_not_found", "Unknown model")
		return
	}
	v2Snapshot(w, r, map[string]any{"data": rows, "partial": partial}, now)
}

// The response time changes on each read. Validate just the observed facts.
func v2Snapshot(w http.ResponseWriter, r *http.Request, value any, now time.Time) {
	raw, err := json.Marshal(value)
	if err != nil {
		piError(w, "", 500, "api_error", "Invalid snapshot")
		return
	}
	tag := fmt.Sprintf(`W/"%x"`, sha256.Sum256(raw))
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", tag)
	for _, v := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		if strings.TrimSpace(v) == tag || strings.TrimSpace(v) == "*" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if snapshot, ok := value.(map[string]any); ok {
		snapshot["as_of"] = now
		writeJSON(w, snapshot)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func piRejectedSignature(raw []byte) bool {
	message := strings.ToLower(string(raw))
	return strings.Contains(message, "signature") && (strings.Contains(message, "thinking") || strings.Contains(message, "invalid signature"))
}

func piStripEncryptedReasoning(payload map[string]json.RawMessage) bool {
	var items []json.RawMessage
	if json.Unmarshal(payload["input"], &items) != nil {
		return false
	}
	kept := slices.DeleteFunc(items, func(item json.RawMessage) bool {
		var block struct {
			Type      string
			Encrypted string `json:"encrypted_content"`
		}
		return json.Unmarshal(item, &block) == nil && block.Type == "reasoning" && block.Encrypted != ""
	})
	if len(kept) == len(items) {
		return false
	}
	payload["input"], _ = json.Marshal(kept)
	return true
}

type v2PlacementScope struct{}
type v2AlternateBodies struct{}

// A retry can reach a different account that advertises another spelling.
func (allowed piEligibility) prepare(req *http.Request, a accounts.Account) (*http.Request, error) {
	if !allowed.accepts(a) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errAccountUnavailable
	}
	bodies, _ := req.Context().Value(v2AlternateBodies{}).(map[string][]byte)
	body := bodies[allowed[piAccountIdentity(a)].model]
	if body == nil {
		return req, nil
	}
	next := req.Clone(req.Context())
	_ = req.Body.Close()
	next.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	next.Body, _ = next.GetBody()
	next.ContentLength = int64(len(body))
	next.Header.Del("Content-Length")
	return next, nil
}
