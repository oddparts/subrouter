package proxy

import (
	"net/http"
	"strings"
)

const v2BedrockNativePrefix = v2Base + "/p/bedrock/native/model/"

// v2Compat reuses the existing vendor adapters after narrowing their paths to
// the operations advertised by API v2.
func (s Server) v2Compat(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	claudePath := strings.TrimPrefix(path, v2Base+"/c/claude-code")
	switch claudePath {
	case "/v1/models":
		if r.Method != http.MethodGet {
			v2CompatMethodNotAllowed(w, "GET")
			return
		}
		s.serveV2CompatProxy(w, r, claudeCodeMount+claudePath)
		return
	case "/v1/messages", "/v1/messages/count_tokens":
		if r.Method != http.MethodPost {
			v2CompatMethodNotAllowed(w, "POST")
			return
		}
		s.serveV2CompatProxy(w, r, claudeCodeMount+claudePath)
		return
	}

	if strings.HasPrefix(path, v2BedrockNativePrefix) {
		if r.Method != http.MethodPost {
			v2CompatMethodNotAllowed(w, "POST")
			return
		}
		modelAndOperation := strings.TrimPrefix(path, v2BedrockNativePrefix)
		model, operation, ok := strings.Cut(modelAndOperation, "/")
		if !ok || !validV2BedrockModel(model) || model != r.PathValue("model") {
			http.NotFound(w, r)
			return
		}
		if operation != "invoke" && operation != "invoke-with-response-stream" {
			http.NotFound(w, r)
			return
		}
		if _, presented := presentedSessionLeaseToken(r); presented {
			http.Error(w, "session lease does not allow this operation", http.StatusForbidden)
			return
		}
		if s.RequireSessionLease {
			http.NotFound(w, r)
			return
		}
		s.serveV2CompatBedrock(w, r, "/bedrock/model/"+modelAndOperation)
		return
	}

	switch path {
	case v2Base + "/p/antigravity/native/v1internal:generateContent":
		if r.Method != http.MethodPost {
			v2CompatMethodNotAllowed(w, "POST")
			return
		}
		if _, presented := presentedSessionLeaseToken(r); presented {
			http.Error(w, "session lease does not allow this operation", http.StatusForbidden)
			return
		}
		s.serveV2CompatProxy(w, r, "/antigravity/v1internal:generateContent")
		return
	case v2Base + "/p/antigravity/native/v1internal:streamGenerateContent":
		if r.Method != http.MethodPost {
			v2CompatMethodNotAllowed(w, "POST")
			return
		}
		if _, presented := presentedSessionLeaseToken(r); presented {
			http.Error(w, "session lease does not allow this operation", http.StatusForbidden)
			return
		}
		s.serveV2CompatProxy(w, r, "/antigravity/v1internal:streamGenerateContent")
		return
	default:
		http.NotFound(w, r)
	}
}

func (s Server) serveV2CompatProxy(w http.ResponseWriter, r *http.Request, path string) {
	clone := r.Clone(r.Context())
	u := *r.URL
	u.Path, u.RawPath = path, ""
	clone.URL = &u
	clone.RequestURI = u.RequestURI()
	if strings.HasPrefix(path, "/antigravity/") {
		stripV2CompatClientCredentials(clone.Header, s.LocalProxyToken)
	}
	s.proxyHandler().ServeHTTP(w, clone)
}

func (s Server) serveV2CompatBedrock(w http.ResponseWriter, r *http.Request, path string) {
	cfg := s.Bedrock
	if cfg != nil && cfg.GatewayToken != "" && !matchesConfiguredBearerToken(r, cfg.GatewayToken, "X-Api-Key") {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	clone := r.Clone(r.Context())
	u := *r.URL
	u.Path, u.RawPath = path, ""
	clone.URL = &u
	clone.RequestURI = u.RequestURI()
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

func v2CompatMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}
