package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

// A format-specific rejection is not evidence that the model rejects all images.
func TestClaudeCodeImageFormatFailureKeepsOtherFormatsEligible(t *testing.T) {
	var badFormat, validFormat atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/provider/v1/models": jsonHandler(`{"data":[{"id":"model-mm","supports_image_in":true}]}`),
		"/provider/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			if strings.Contains(string(body), "image/tiff") {
				badFormat.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","code":"unsupported_image_format","message":"Unsupported modality image/tiff; image/png is accepted"}}`)
				return
			}
			validFormat.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n")
		},
	})
	s := Server{DeepSeekUpstream: up.url(t, "/provider"), Accounts: []accounts.Account{{ID: "image-account", Provider: accounts.ProviderDeepSeek, AuthMode: accounts.AuthModeAPIKey, Token: "fake-review-key"}}, Sessions: newSessionStore(t)}
	h := s.Handler()
	t.Cleanup(claudeCodeBackground.Wait)
	request := func(mime string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"model":"claude-sr.deepseek.model-mm","max_tokens":16,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":%q,"data":"YQ=="}}]}]}`, mime)
		r := httptest.NewRequest("POST", "http://subrouter.local/claude-code/v1/messages", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("User-Agent", "claude-cli/2.1.332 (external, cli)")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	first := request("image/tiff")
	if first.Code != http.StatusBadRequest || badFormat.Load() != 1 {
		t.Fatalf("invalid format=%d bad sends=%d body=%s", first.Code, badFormat.Load(), first.Body.String())
	}
	second := request("image/png")
	if second.Code != http.StatusOK || validFormat.Load() != 1 {
		t.Fatalf("valid PNG denied after TIFF rejection: status=%d valid sends=%d body=%s", second.Code, validFormat.Load(), second.Body.String())
	}
}
