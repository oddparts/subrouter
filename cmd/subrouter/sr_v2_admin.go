package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

const (
	srV2AccountSelectorPrefix = "id:"
	srV2AdminAccounts         = "/admin/accounts/"
	srV2Imports               = "/admin/imports"
)

var srV2AccountIDPattern = regexp.MustCompile(`^[0-9abcdefghjkmnpqrstvwxyz]{8}$`)

func srV2AccountSelector(selector string) (string, bool, error) {
	id, explicit := strings.CutPrefix(selector, srV2AccountSelectorPrefix)
	if explicit && !srV2AccountIDPattern.MatchString(id) {
		return "", true, fmt.Errorf("expected an eight-character account ID after id:")
	}
	return id, explicit, nil
}

func (r srRunner) serverV2ImportClient(ctx context.Context, server srServerConfig) (*srV2Client, error) {
	base, err := protectedServerControlBaseURL(server)
	if err != nil {
		return nil, err
	}
	return r.serverV2ClientAt(ctx, server, base, 30*time.Second, serverAccountImportToken(server))
}

func srV2IdempotencyHeaders() http.Header {
	var key [16]byte
	_, _ = rand.Read(key[:])
	return http.Header{"Idempotency-Key": {hex.EncodeToString(key[:])}}
}

func (r srRunner) serverV2AccountPolicyRequest(ctx context.Context, server srServerConfig, method, provider, id, operation string, body any, out *remoteAccountPolicy) error {
	v2, err := r.serverV2Client(ctx, server, 15*time.Second)
	if err != nil {
		return err
	}
	path := srV2AdminAccounts + id
	template := srV2AdminAccounts + "{id}"
	if method == http.MethodPatch {
		path += "/policy"
		template += "/policy"
	} else if operation == "rename" {
		path += "/rename"
		template += "/rename"
	}
	if !v2.supports(http.MethodGet, srV2Accounts) || !v2.supports(http.MethodGet, srV2AdminAccounts+"{id}/policy") || !v2.supports(method, template) {
		return fmt.Errorf("server %s does not advertise this operation for an opaque account ID", server.Name)
	}
	inventory, err := v2.fetchAccounts(ctx)
	if err != nil {
		return err
	}
	found := false
	for _, account := range inventory {
		if account.ID == id && string(account.Pool) == provider {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("no %s account has ID %s on server %s", provider, id, server.Name)
	}
	var current struct {
		Revision string `json:"revision"`
	}
	if err := v2.do(ctx, http.MethodGet, srV2AdminAccounts+id+"/policy", nil, &current); err != nil {
		return err
	}
	if current.Revision == "" {
		return fmt.Errorf("server %s returned no account policy revision", server.Name)
	}
	headers := http.Header{"If-Match": {current.Revision}}
	var response any
	if out != nil {
		response = out
	}
	if err := v2.doWithHeaders(ctx, method, path, body, response, headers); err != nil {
		return err
	}
	if out != nil {
		if out.Revision == "" {
			return fmt.Errorf("server %s returned no updated account policy revision", server.Name)
		}
		out.ID, out.Provider = srV2AccountSelectorPrefix+id, accounts.Provider(provider)
	}
	return nil
}

func (r srRunner) checkServerImportProvider(server srServerConfig, provider accounts.Provider, providers []string) error {
	for _, advertised := range providers {
		if strings.EqualFold(strings.TrimSpace(advertised), string(provider)) {
			return nil
		}
	}
	return fmt.Errorf("server %s does not advertise %s account import; run '%s install %s' first", server.Name, provider, r.serverCommand(), server.Name)
}

func (r srRunner) checkServerV2AccountImport(ctx context.Context, server srServerConfig, provider accounts.Provider) (bool, error) {
	v2, err := r.serverV2ImportClient(ctx, server)
	if err != nil || !v2.supports(http.MethodGet, srV2Imports) {
		return false, err
	}
	var response struct {
		OK        bool     `json:"ok"`
		Providers []string `json:"providers"`
	}
	if err := v2.do(ctx, http.MethodGet, srV2Imports, nil, &response); err != nil {
		return true, err
	}
	if !response.OK {
		return true, fmt.Errorf("server %s returned an invalid account-import preflight", server.Name)
	}
	if provider != "" {
		return true, r.checkServerImportProvider(server, provider, response.Providers)
	}
	return true, nil
}

func (r srRunner) postServerV2AccountImport(ctx context.Context, server srServerConfig, input serverAccountImportRequest, body []byte) (bool, error) {
	if input.Kimi != nil && input.Kimi.Remove || input.Antigravity != nil && input.Antigravity.Remove {
		return false, nil
	}
	// Qwen quota sign-in resumes pending browser credentials through its
	// existing protected workflow, which identifies accounts by private label.
	if qwen := input.QwenSubscription; qwen != nil && (qwen.Remove || qwen.QuotaSession != nil || qwen.RemoveQuota) {
		return false, nil
	}
	v2, err := r.serverV2ImportClient(ctx, server)
	if err != nil || !v2.supports(http.MethodPost, srV2Imports) {
		return false, err
	}
	var response struct {
		OK bool `json:"ok"`
	}
	if err := v2.doWithHeaders(ctx, http.MethodPost, srV2Imports, json.RawMessage(body), &response, srV2IdempotencyHeaders()); err != nil {
		var httpErr *srV2HTTPError
		if errors.As(err, &httpErr) {
			reason := serverAccountImportFailureReason([]byte(httpErr.Detail), body)
			return true, redactServerRequestError(fmt.Errorf("server %s account import failed (HTTP %d): %s", server.Name, httpErr.StatusCode, reason), server)
		}
		return true, err
	}
	if !response.OK {
		return true, fmt.Errorf("server %s returned an invalid account-import response", server.Name)
	}
	return true, nil
}
