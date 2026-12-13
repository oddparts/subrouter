package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/buildversion"
	"oddparts.dev/subrouter/session"
)

const v2Base = "/api/v2"

//go:embed v2.openapi.json
var v2Spec []byte

var v2APIs = map[string]string{
	"/c/anthropic/v1/messages":   claudeCodeAPIMessages,
	"/c/openai/responses":        claudeCodeAPIResponses,
	"/c/openai/chat/completions": claudeCodeAPIChat,
}

func v2Path(path string) bool { return path == v2Base || strings.HasPrefix(path, v2Base+"/") }

func v2Operation(path, method string) (read, ok bool) {
	path = strings.TrimPrefix(path, v2Base)
	switch method {
	case http.MethodGet:
		switch path {
		case "", "/", "/capabilities", "/openapi.json", "/usage":
			return true, true
		case "/models":
			return false, true
		}
		return false, strings.HasPrefix(path, "/models/") && len(path) > len("/models/")
	case http.MethodPost:
		return false, v2APIs[path] != ""
	}
	return false, false
}

func v2Selector(r *http.Request) bool {
	if _, present, _ := session.ExtractAccountIDWithPresence(r); present {
		return true
	}
	for _, k := range []string{"X-Subrouter-Preferred-Account-ID", "X-Subrouter-Provider", "X-Subrouter-Model", "X-Model", "X-Subrouter-OpenAI", azureCodexForceHeader} {
		if r.Header.Get(k) != "" {
			return true
		}
	}
	q := r.URL.Query()
	return q.Has("model") || q.Has("provider") || q.Has("account") || q.Has("account_id")
}

func (s Server) serveV2(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, v2Base)
	api := v2APIs[path]
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Subrouter-Request-ID", rand.Text())
	if !s.localProxyAuthorized(r) {
		piError(w, api, 401, "authentication_error", "Unauthorized")
		return
	}
	if _, ok := v2Operation(r.URL.Path, r.Method); !ok {
		piError(w, api, 404, "not_found_error", "Unknown endpoint")
		return
	}
	if v2Selector(r) {
		piError(w, api, 400, "unsupported_selector", "Select the model in the request body")
		return
	}
	if _, presented := presentedSessionLeaseToken(r); presented || s.RequireSessionLease || s.CredentialBroker != nil {
		piError(w, api, 403, "permission_error", "This endpoint requires pool access")
		return
	}
	r, finish, ok := s.beginClaudeCodeRequest(w, r)
	if !ok {
		return
	}
	defer finish()
	switch path {
	case "/openapi.json":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(v2Spec)
		return
	case "", "/", "/capabilities":
		w.Header().Set("Link", `</api/v2/openapi.json>; rel="service-desc"; type="application/json"`)
		ops := []string{"GET /", "GET /openapi.json", "GET /capabilities", "GET /models", "GET /models/{id}", "GET /usage"}
		for p := range v2APIs {
			ops = append(ops, "POST "+p)
		}
		slices.Sort(ops)
		caps := map[string]any{"operations": ops, "transports": []string{"http", "sse"}, "interfaces": []any{
			map[string]any{"base_path": "/c/openai", "protocols": []string{claudeCodeAPIChat, claudeCodeAPIResponses}, "translates": false},
			map[string]any{"base_path": "/c/anthropic", "protocols": []string{claudeCodeAPIMessages}, "translates": false},
		}}
		if path == "/capabilities" {
			writeJSON(w, caps)
			return
		}
		writeJSON(w, map[string]any{"api_version": "v2", "server_version": buildversion.Version(), "capabilities": caps, "links": map[string]string{"openapi": "openapi.json", "capabilities": "capabilities", "models": "models", "usage": "usage"}})
		return
	}
	if r.Method == http.MethodGet {
		s.v2Discovery(w, r, path)
		return
	}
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
	for _, m := range models {
		if m.ID != piCanonical(id) {
			continue
		}
		if m.API != api {
			piError(w, api, 400, "unsupported_protocol", "Use "+m.API+" for this model")
			return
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
	if len(t.Aliases) > 0 {
		alternatives := map[string][]byte{}
		for _, binding := range t.allowed {
			if binding.model != t.wireModel && alternatives[binding.model] == nil {
				payload["model"], _ = json.Marshal(binding.model)
				alternatives[binding.model], _ = json.Marshal(payload)
			}
		}
		payload["model"], _ = json.Marshal(t.wireModel)
		r = r.WithContext(context.WithValue(r.Context(), v2AlternateBodies{}, alternatives))
	}
	send := func() *ccInnerResponse {
		body, _ := json.Marshal(payload)
		return s.claudeCodeInner(r, "POST", path, h.Clone(), body)
	}
	resp := send()
	if resp.status != 400 || subrouterNoRetryRequest(r) || !recoveryBudgetAvailable(r.Context()) {
		return resp
	}
	raw := resp.readAll()
	if t.route.Codex && azureCodexEncryptedContentRejected(raw) && piStripEncryptedReasoning(payload) ||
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

func (s Server) v2Discovery(w http.ResponseWriter, r *http.Request, path string) {
	var models []piModel
	var partial bool
	switch path {
	case "/usage":
		models, partial = s.piCachedCatalog(r)
	case "/models":
		models, partial = s.piCatalog(r)
	default:
		models, partial = s.piCatalogForModel(r, strings.TrimPrefix(path, "/models/"))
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
	if path == "/usage" {
		v2Snapshot(w, r, map[string]any{"partial": partial || piUsagePartial(usage), "accounts": usage}, now)
		return
	}
	id := piCanonical(strings.TrimPrefix(path, "/models/"))
	rows := make([]piModel, 0, len(models))
	for _, m := range models {
		if path != "/models" && id != m.ID {
			continue
		}
		m.Quota = m.quota(usage)
		if path != "/models" {
			v2Snapshot(w, r, m, time.Time{})
			return
		}
		rows = append(rows, m)
	}
	if path != "/models" {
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
