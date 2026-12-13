package proxy

import (
	"net/http"
	"slices"
	"strings"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/buildversion"
)

func (s Server) v2Index(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, v2Base)
	w.Header().Set("Link", `</api/v2/openapi.json>; rel="service-desc"; type="application/json"`)
	switch path {
	case "/openapi.json":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(v2Spec)
		return
	case "/health":
		ready := s.ReadyCheck == nil || s.ReadyCheck() == nil
		writeJSON(w, map[string]any{"ready": ready && !s.Lifecycle.Draining(), "version": buildversion.Version()})
		return
	}
	hasAGY, hasGoogle := false, false
	for _, a := range s.accountListContext(r.Context()) {
		if a.Provider == accounts.ProviderAntigravity {
			hasAGY = true
		}
		if a.Provider == accounts.ProviderGemini || a.Provider == accounts.ProviderAntigravity {
			hasGoogle = true
		}
	}
	ops := []string{}
	permissions := []string{}
	links := map[string]string{"capabilities": "capabilities", "openapi": "openapi.json"}
	for _, op := range v2Routes {
		if strings.HasPrefix(op.path, "/p/antigravity/") && !hasAGY {
			continue
		}
		if !hasGoogle && (strings.HasPrefix(op.path, "/c/google/") || op.method == "GET" && strings.HasPrefix(op.path, "/c/openai/")) {
			continue
		}
		if !s.v2Allowed(r, op) {
			continue
		}
		if op.global() && r.Context().Value(v2GlobalKey{}) == nil {
			continue
		}
		ops = append(ops, op.method+" "+op.path)
		if !slices.Contains(permissions, op.permission) {
			permissions = append(permissions, op.permission)
		}
		switch op.path {
		case "/models", "/usage", "/events", "/providers":
			key := op.path[1:]
			links[key] = key
		}
	}
	slices.Sort(ops)
	if path == "/whoami" {
		scope := "default"
		if access, ok := r.Context().Value(v2TenantContext{}).(v2Access); ok {
			scope = access.id
		}
		writeJSON(w, map[string]any{"scope": scope, "permissions": permissions})
		return
	}
	interfaces := []any{}
	if slices.Contains(permissions, "pool") {
		interfaces = []any{
			map[string]any{"base_path": "/c/openai", "protocols": []string{claudeCodeAPIChat, claudeCodeAPIResponses}, "translates": hasGoogle},
			map[string]any{"base_path": "/c/anthropic", "protocols": []string{claudeCodeAPIMessages}, "translates": hasGoogle},
			map[string]any{"base_path": "/c/claude-code", "protocols": []string{claudeCodeAPIMessages}, "translates": true},
		}
	}
	transports := []string{"http", "sse"}
	if hasGoogle && slices.Contains(permissions, "pool") {
		interfaces = append(interfaces, map[string]any{"base_path": "/c/google", "protocols": []string{googleNativeAPI}, "translates": false})
		transports = append(transports, "websocket")
	}
	caps := map[string]any{"operations": ops, "transports": transports, "interfaces": interfaces, "receipt_proof_header": "X-Subrouter-Receipt-Proof"}
	if path == "/capabilities" {
		writeJSON(w, caps)
		return
	}
	writeJSON(w, map[string]any{"api_version": "v2", "server_version": buildversion.Version(), "capabilities": caps, "links": links})
}

type v2GlobalKey struct{}
