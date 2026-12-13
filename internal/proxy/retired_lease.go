package proxy

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
)

func rejectRetiredLeases(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !rejectRetiredLease(w, r, r.URL.Path) {
			next.ServeHTTP(w, r)
		}
	})
}

func rejectRetiredLease(w http.ResponseWriter, r *http.Request, path string) bool {
	if v2Path(path) {
		return false // V2 rejects retired credentials in its own error format.
	}
	if strings.HasPrefix(path, claudeCodeMount+"/") {
		path = strings.TrimPrefix(path, claudeCodeMount)
	}
	for _, endpoint := range []string{"/internal/v1/session-leases", "/_subrouter/leases"} {
		if path == endpoint || strings.HasPrefix(path, endpoint+"/") {
			http.Error(w, "leases have been removed", http.StatusGone)
			return true
		}
	}
	if retiredLeaseCredential(r) {
		http.Error(w, "session lease credentials have been removed", http.StatusUnauthorized)
		return true
	}
	return false
}

func retiredLeaseCredential(r *http.Request) bool {
	scheme, bearer, _ := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	return len(r.Header.Values("X-Subrouter-Lease")) > 0 ||
		strings.EqualFold(scheme, "Bearer") && retiredLeaseToken(strings.TrimSpace(bearer)) ||
		retiredLeaseToken(strings.TrimSpace(r.Header.Get("X-Api-Key")))
}

func retiredLeaseToken(value string) bool {
	if len(value) > 4096 {
		return false
	}
	header, _, ok := strings.Cut(value, ".")
	if !ok || strings.Count(value, ".") != 2 {
		return false
	}
	var token struct {
		Type string `json:"typ"`
	}
	for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.StdEncoding, base64.RawURLEncoding, base64.URLEncoding} {
		decoded, err := enc.DecodeString(header)
		if err == nil {
			return json.Unmarshal(decoded, &token) == nil && token.Type == "SRLEASE"
		}
	}
	return false
}
