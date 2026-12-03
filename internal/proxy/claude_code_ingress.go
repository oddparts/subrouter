package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/session"
)

type claudeCodeLogicalKey struct{}

// The marker is internal and tied to this lifecycle. A nested handler may skip
// logical admission, but still performs credential, policy and physical checks.
type claudeCodeLogicalRequest struct {
	lifecycle *Lifecycle
	lease     *sessionLease
}

func (s Server) claudeCodeLogical(r *http.Request) *claudeCodeLogicalRequest {
	logical, _ := r.Context().Value(claudeCodeLogicalKey{}).(*claudeCodeLogicalRequest)
	if logical != nil && logical.lifecycle == s.Lifecycle {
		return logical
	}
	return nil
}

func (s Server) beginClaudeCodeRequest(w http.ResponseWriter, r *http.Request) (*http.Request, func(), bool) {
	lease, presented, err := s.resolveSessionLease(r)
	if presented && err != nil {
		http.Error(w, "invalid session lease", http.StatusUnauthorized)
		return r, nil, false
	}
	if !presented && s.RequireSessionLease {
		http.Error(w, "session lease required", http.StatusUnauthorized)
		return r, nil, false
	}
	logical := &claudeCodeLogicalRequest{lifecycle: s.Lifecycle}
	if presented {
		// Model-bound checks happen after bounded parsing, before any local state
		// change. Endpoint/token checks must not wait for a client upload.
		messages := r.Method == http.MethodPost && (r.URL.Path == "/v1/messages" || r.URL.Path == "/v1/messages/count_tokens")
		catalog := r.Method == http.MethodGet && r.URL.Path == "/v1/models" && lease.Provider == accounts.ProviderCodex && lease.AuthMode == accounts.AuthModeOAuth
		if !messages && !catalog {
			http.Error(w, "session lease does not allow the requested endpoint", http.StatusForbidden)
			return r, nil, false
		}
		logical.lease = &lease
		r.Header.Set("X-Subrouter-Account-ID", lease.AccountID)
	}
	if _, _, err := session.ExtractAccountIDWithPresence(r); err != nil {
		http.Error(w, "invalid forced account selector", http.StatusBadRequest)
		return r, nil, false
	}
	if s.Lifecycle != nil && s.Lifecycle.Quiesced() {
		http.Error(w, "subrouter is quiesced", http.StatusServiceUnavailable)
		return r, nil, false
	}
	if s.Lifecycle != nil && s.Lifecycle.Draining() {
		// A lease proves the exact existing session without interpreting an alias
		// or trusting a caller-supplied session id from a different authority.
		if logical.lease == nil || !s.allowDrainingProxyRequest(lease.Agent, lease.SessionKey) {
			http.Error(w, "subrouter is draining", http.StatusServiceUnavailable)
			return r, nil, false
		}
	}
	finish, admitted := s.Lifecycle.TryBeginProxyRequest()
	if !admitted {
		http.Error(w, "subrouter is quiesced", http.StatusServiceUnavailable)
		return r, nil, false
	}
	return r.WithContext(context.WithValue(r.Context(), claudeCodeLogicalKey{}, logical)), finish, true
}

func (s Server) validateClaudeCodeLease(r *http.Request, raw []byte, effectiveModel string, classifier bool) error {
	logical := s.claudeCodeLogical(r)
	if logical == nil || logical.lease == nil {
		return nil
	}
	lease := logical.lease
	probe := r.Clone(r.Context())
	probe.Body = io.NopCloser(bytes.NewReader(raw))
	models, err := requestJSONModels(probe, claudeCodeMaxBody)
	if err != nil {
		return err
	}
	if len(models) == 0 {
		return errors.New("request body model is required")
	}
	if classifier {
		if len(models) != 1 {
			return errors.New("classifier request must select one model")
		}
		models[0] = effectiveModel
	}
	models = append(models, r.URL.Query()["model"]...)
	for _, model := range models {
		name, id, _ := parseClaudeCodeModel(model)
		path := "/v1/messages"
		if name != "claude" {
			route, ok := s.claudeCodeRoute(r.Context(), name)
			if !ok {
				return errors.New("requested model route is unavailable")
			}
			route, err = s.claudeCodeLeaseRoute(r, route)
			if err != nil {
				return err
			}
			path = route.MessagesPath
		}
		target := probe.Clone(probe.Context())
		u := *target.URL
		u.Path, u.RawPath = path, ""
		target.URL = &u
		if !lease.allowsRequest(target) {
			return errors.New("session lease does not allow the requested model route")
		}
		if lease.Model != "" && session.NormalizeModel(id) != lease.Model {
			return errors.New("request body model conflicts with lease")
		}
	}
	return nil
}

// A mounted alias must enter through the capability's registered protocol and
// path. This avoids broadening allowsRequest merely to accept frontend aliases.
func (s Server) claudeCodeLeaseRoute(r *http.Request, route claudeCodeRoute) (claudeCodeRoute, error) {
	logical := s.claudeCodeLogical(r)
	if logical == nil || logical.lease == nil {
		return route, nil
	}
	lease := logical.lease
	owner := lease.Provider
	if owner == accounts.ProviderQwen {
		for _, account := range s.accountListContext(r.Context()) {
			if account.ID == lease.AccountID && account.AuthMode == lease.AuthMode {
				owner = account.Provider
				break
			}
		}
	}
	if route.AccountProvider != owner || route.AuthMode != "" && route.AuthMode != lease.AuthMode {
		return route, errors.New("session lease does not allow the requested backend")
	}
	if entry, ok := keyedProviderFor(lease.Provider); ok {
		route.API = entry.LeaseAPI
		route.MessagesPath = entry.LeasePath
	}
	return route, nil
}

func claudeCodeUnsupportedImages(req ccRequest) bool {
	found := false
	ccEachBlock(req, func(block map[string]any) map[string]any {
		found = found || block["type"] == "image"
		return block
	})
	return found
}

func claudeCodeExplicitThinking(req ccRequest) bool {
	_, ok := req["thinking"].(map[string]any)
	return ok
}

func claudeCodeCompatibleEffort(req ccRequest, facts claudeCodeFacts) bool {
	effort := ccEffort(req)
	if effort == "" || len(facts.Efforts) == 0 {
		return true
	}
	for _, allowed := range facts.Efforts {
		if effort == allowed || effort == "max" && allowed == "xhigh" {
			return true
		}
	}
	return false
}

func claudeCodeCanonicalSession(r *http.Request) string {
	id := r.Header.Get("X-Claude-Code-Session-Id")
	if agent := r.Header.Get("X-Claude-Code-Agent-Id"); id != "" && agent != "" {
		id += ":" + agent
	}
	return strings.TrimSpace(id)
}
