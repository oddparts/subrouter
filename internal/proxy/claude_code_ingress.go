package proxy

import (
	"context"
	"net/http"
	"strings"

	"oddparts.dev/subrouter/session"
)

type claudeCodeLogicalKey struct{}

// The marker is internal and tied to this lifecycle. A nested handler may skip
// logical admission, but still performs credential, policy and physical checks.
type claudeCodeLogicalRequest struct {
	lifecycle *Lifecycle
}

func (s Server) claudeCodeLogical(r *http.Request) *claudeCodeLogicalRequest {
	logical, _ := r.Context().Value(claudeCodeLogicalKey{}).(*claudeCodeLogicalRequest)
	if logical != nil && logical.lifecycle == s.Lifecycle {
		return logical
	}
	return nil
}

func (s Server) beginClaudeCodeRequest(w http.ResponseWriter, r *http.Request) (*http.Request, func(), bool) {
	if _, _, err := session.ExtractAccountIDWithPresence(r); err != nil {
		http.Error(w, "invalid forced account selector", http.StatusBadRequest)
		return r, nil, false
	}
	if s.Lifecycle != nil && s.Lifecycle.Quiesced() {
		http.Error(w, "subrouter is quiesced", http.StatusServiceUnavailable)
		return r, nil, false
	}
	if s.Lifecycle != nil && s.Lifecycle.Draining() {
		http.Error(w, "subrouter is draining", http.StatusServiceUnavailable)
		return r, nil, false
	}
	finish, admitted := s.Lifecycle.TryBeginProxyRequest()
	if !admitted {
		http.Error(w, "subrouter is quiesced", http.StatusServiceUnavailable)
		return r, nil, false
	}
	logical := &claudeCodeLogicalRequest{lifecycle: s.Lifecycle}
	return r.WithContext(context.WithValue(r.Context(), claudeCodeLogicalKey{}, logical)), finish, true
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
