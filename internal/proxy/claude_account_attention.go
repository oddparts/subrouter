package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/manaflow-ai/subrouter/internal/accounts"
	agentclaude "github.com/manaflow-ai/subrouter/internal/agents/claude"
)

// A rejected pooled grant is an upstream account problem. Returning its 401
// unchanged makes coding clients ask the user to log in to the client again.
// Apply this only after recovery and original-response observation have run.
func clarifyClaudeAccountFailure(response *http.Response, account accounts.Account) {
	if response == nil || account.Provider != accounts.ProviderClaude || account.AuthMode != accounts.AuthModeOAuth ||
		(response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusForbidden) {
		return
	}
	envelope := agentclaude.ParseErrorEnvelope(decodedUpstreamBody(peekResponseBodyPrefix(response), response.Header))
	kind := agentclaude.ClassifyCredentialDeath(response.StatusCode, envelope.Type, envelope.Message)
	var message string
	switch kind {
	case agentclaude.CredentialDeathRevoked:
		message = "Subrouter: Anthropic revoked a pooled Claude account's OAuth credential. Check that account's subscription renewal, then reauthorize it on the Subrouter server if access is still rejected. The request could not be completed using the allowed accounts."
	case agentclaude.CredentialDeathOrgOAuthDisallowed:
		message = "Subrouter: Anthropic disabled OAuth access for a pooled Claude account's organization. Restore the provider organization permission or select an allowed account on the Subrouter server."
	default:
		return
	}
	requestID := envelope.RequestID
	if requestID == "" {
		requestID = agentclaude.BoundedToken(response.Header.Get("Request-Id"))
	}
	payload := struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		RequestID string `json:"request_id,omitempty"`
	}{Type: "error", RequestID: requestID}
	payload.Error.Type, payload.Error.Code, payload.Error.Message = "api_error", "upstream_account_unavailable", message
	body, _ := json.Marshal(payload)
	upstreamStatus := response.StatusCode
	if response.Body != nil {
		_ = response.Body.Close()
	}
	response.StatusCode, response.Status = http.StatusServiceUnavailable, "503 Service Unavailable"
	response.Body, response.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	response.TransferEncoding, response.Uncompressed = nil, false
	if response.Header == nil {
		response.Header = make(http.Header)
	}
	for _, key := range []string{"Content-Encoding", "Content-Length", "Transfer-Encoding", "WWW-Authenticate", "Set-Cookie", "Retry-After"} {
		response.Header.Del(key)
	}
	response.Header.Set("Content-Type", "application/json")
	response.Header.Set("X-Should-Retry", "false")
	if upstreamStatus == http.StatusUnauthorized {
		response.Header.Set("X-Subrouter-Upstream-Status", "401")
	} else {
		response.Header.Set("X-Subrouter-Upstream-Status", "403")
	}
}
