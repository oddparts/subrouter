package proxy

import (
	"net/http"
	"strings"
)

func (s Server) v2Compat(w http.ResponseWriter, r *http.Request) {
	op := v2Match(r)
	if path, ok := strings.CutPrefix(op.path, "/c/claude-code/"); ok {
		s.serveV2CompatProvider(w, r, claudeCodeMount+"/"+path)
		return
	}
	if path, ok := strings.CutPrefix(op.path, "/p/antigravity/native/"); ok {
		s.serveV2CompatProvider(w, r, "/antigravity/"+path)
		return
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
