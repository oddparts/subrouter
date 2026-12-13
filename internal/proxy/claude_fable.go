package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"oddparts.dev/subrouter/session"
)

// claudeFableModel reports whether a Claude request targets a Fable model.
func claudeFableModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "fable")
}

func (s Server) claudeFableEnabled() bool {
	return s.ClaudeFableAPIKey != ""
}

// claudeFableRequest reports whether this is a Claude Messages call for a Fable
// model. ExtractModel restores the request body after probing it.
func (s Server) claudeFableRequest(r *http.Request) bool {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/v1/messages") {
		return false
	}
	return claudeFableModel(session.ExtractModel(r, s.MaxBodyBytes))
}

// Restore the request body on fallback failure so the caller can continue.
func (s Server) serveClaudeFableFallback(w http.ResponseWriter, r *http.Request) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, replayablePostMaxBodyBytes))
	if err != nil {
		return false
	}
	resp, ok := s.claudeFableFallbackResponse(r, body)
	if !ok {
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		return false
	}
	if s.Logger != nil {
		s.Logger.Warn("serving claude fable via fallback chain", "reason", "no_usable_account", "fallback_status", resp.StatusCode)
	}
	defer resp.Body.Close()
	for key, values := range resp.Header {
		if isHopByHopHeader(key) {
			continue
		}
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	markUpstreamResponse(r.Context(), true)
	w.WriteHeader(resp.StatusCode)
	flushingCopy(w, resp.Body)
	return true
}

func (s Server) claudeFableFallbackResponse(r *http.Request, body []byte) (*http.Response, bool) {
	if !s.claudeFableEnabled() {
		return nil, false
	}
	resp, err := s.claudeFableAPIKeyResponse(r, body)
	if err != nil {
		if s.Logger != nil && r.Context().Err() == nil {
			s.Logger.Error("claude-fable api-key request failed", "error", err)
		}
		return nil, false
	}
	return resp, true
}

func flushingCopy(w http.ResponseWriter, src io.Reader) {
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			return
		}
	}
}

func isHopByHopHeader(key string) bool {
	switch strings.ToLower(key) {
	case "connection", "proxy-connection", "keep-alive", "transfer-encoding",
		"te", "trailer", "upgrade", "proxy-authenticate", "proxy-authorization":
		return true
	}
	return false
}

// claudeFableAPIKeyResponse forwards a Fable request to Anthropic using the
// dedicated Fable API key (x-api-key). It strips the context_management field
// that the Messages API rejects with "Extra inputs are not permitted", and drops
// the OAuth-only auth so the api key is authoritative. The response is native
// Anthropic (SSE or JSON), so it forwards with no transcoding.
func (s Server) claudeFableAPIKeyResponse(r *http.Request, body []byte) (*http.Response, error) {
	body = stripClaudeUnsupportedFields(body)

	upstream := s.ClaudeUpstream
	if upstream == nil {
		upstream = &url.URL{Scheme: "https", Host: "api.anthropic.com"}
	}
	target := *upstream
	target.Path = strings.TrimRight(upstream.Path, "/") + r.URL.Path
	target.RawQuery = r.URL.RawQuery

	outReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for key, values := range r.Header {
		lower := strings.ToLower(key)
		if isHopByHopHeader(key) || lower == "authorization" || lower == "x-api-key" || lower == "host" || lower == "content-length" {
			continue
		}
		for _, value := range values {
			outReq.Header.Add(key, value)
		}
	}
	// The handler-level fallback passes the client's unstripped request:
	// Subrouter control headers (session, user email, lease, retry policy)
	// and forwarding headers must not reach api.anthropic.com.
	session.StripSubrouterHeaders(outReq.Header)
	stripOutboundForwardingHeaders(outReq.Header)
	stripClientAcceptEncoding(outReq.Header)
	for key := range outReq.Header {
		if strings.HasPrefix(strings.ToLower(key), "x-subrouter-") {
			outReq.Header.Del(key)
		}
	}
	outReq.Header.Set("X-Api-Key", s.ClaudeFableAPIKey)
	removeCommaHeaderValue(outReq.Header, "Anthropic-Beta", claudeOAuthBetaHeader)
	if outReq.Header.Get("Anthropic-Version") == "" {
		outReq.Header.Set("Anthropic-Version", "2023-06-01")
	}
	outReq.Host = target.Host
	outReq.ContentLength = int64(len(body))

	transport := s.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if err := beginRecoverySend(outReq); err != nil {
		return nil, err
	}
	return transport.RoundTrip(outReq)
}

// stripClaudeUnsupportedFields removes request fields the Anthropic Messages API
// rejects for direct (non-OAuth) calls, notably context_management, which Claude
// Code sends but the endpoint refuses with "Extra inputs are not permitted".
func stripClaudeUnsupportedFields(body []byte) []byte {
	var payload map[string]json.RawMessage
	if json.Unmarshal(body, &payload) != nil {
		return body
	}
	changed := false
	for _, field := range []string{"context_management"} {
		if _, ok := payload[field]; ok {
			delete(payload, field)
			changed = true
		}
	}
	if !changed {
		return body
	}
	if rebuilt, err := json.Marshal(payload); err == nil {
		return rebuilt
	}
	return body
}
