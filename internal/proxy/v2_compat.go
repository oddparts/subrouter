package proxy

import (
	"net/http"
	"strings"
)

const v2BedrockNativePrefix = v2Base + "/p/bedrock/native/model/"

func (s Server) v2Compat(w http.ResponseWriter, r *http.Request) {
	op := v2Match(r)
	if path, ok := strings.CutPrefix(op.path, "/c/claude-code/"); ok {
		s.serveV2CompatProvider(w, r, claudeCodeMount+"/"+path)
		return
	}
	if _, presented := presentedSessionLeaseToken(r); presented {
		http.Error(w, "session lease does not allow this operation", http.StatusForbidden)
		return
	}
	if path, ok := strings.CutPrefix(op.path, "/p/antigravity/native/"); ok {
		s.serveV2CompatProvider(w, r, "/antigravity/"+path)
		return
	}
	if path, ok := strings.CutPrefix(op.path, "/p/bedrock/native/"); ok && !s.RequireSessionLease {
		model := r.PathValue("model")
		path = strings.Replace(path, "{model}", model, 1)
		if validV2BedrockModel(model) && r.URL.Path == v2Base+"/p/bedrock/native/"+path {
			s.serveV2CompatBedrock(w, r, "/bedrock/"+path)
			return
		}
	}
	http.NotFound(w, r)
}

func v2AdapterRequest(r *http.Request, path string) *http.Request {
	clone := r.Clone(r.Context())
	clone.URL.Path, clone.URL.RawPath = path, ""
	clone.RequestURI = clone.URL.RequestURI()
	return clone
}

func (s Server) serveV2CompatProvider(w http.ResponseWriter, r *http.Request, path string) {
	clone := v2AdapterRequest(r, path)
	if strings.HasPrefix(path, "/antigravity/") {
		stripV2CompatClientCredentials(clone.Header, s.LocalProxyToken)
	}
	s.serveLegacyProvider(w, clone)
}

func (s Server) serveV2CompatBedrock(w http.ResponseWriter, r *http.Request, path string) {
	cfg := s.Bedrock
	if cfg != nil && cfg.GatewayToken != "" && !matchesConfiguredBearerToken(r, cfg.GatewayToken, "X-Api-Key") {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	clone := v2AdapterRequest(r, path)
	stripV2CompatClientCredentials(clone.Header, "")
	if cfg != nil && cfg.GatewayToken != "" {
		clone.Header.Set("Authorization", "Bearer "+cfg.GatewayToken)
	}
	s.bedrockHandler().ServeHTTP(w, clone)
}

func stripV2CompatClientCredentials(headers http.Header, localToken string) {
	for _, key := range []string{
		"Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key", "X-Auth-Token", "X-Access-Token",
		"Proxy-Authorization", "Cookie", "Set-Cookie",
	} {
		headers.Del(key)
	}
	for key := range headers {
		if strings.HasPrefix(strings.ToLower(key), "x-subrouter-") {
			switch strings.ToLower(key) {
			case "x-subrouter-agent", "x-subrouter-session", "x-subrouter-no-retry":
			default:
				headers.Del(key)
			}
		}
	}
	if localToken != "" {
		headers.Set("Authorization", "Bearer "+localToken)
	}
}

func validV2BedrockModel(model string) bool {
	if model == "" || model == "." || model == ".." || len(model) > 4096 || strings.ContainsAny(model, "/\\") {
		return false
	}
	for _, r := range model {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}
