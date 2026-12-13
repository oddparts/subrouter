package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/session"
)

func (s Server) v2Lease(w http.ResponseWriter, r *http.Request, op v2Route) {
	path := strings.TrimPrefix(r.URL.Path, v2Base)
	api := op.api
	if v2Selector(r) {
		piError(w, api, http.StatusBadRequest, "unsupported_selector", "Select the model in the request body")
		return
	}
	lease, presented, err := s.resolveSessionLease(r)
	if err != nil {
		piError(w, api, http.StatusUnauthorized, "authentication_error", "Invalid or expired session lease")
		return
	}
	if !presented {
		piError(w, api, http.StatusUnauthorized, "authentication_error", "Session lease required")
		return
	}

	if r.Method == http.MethodGet && (path == "/models" || strings.HasPrefix(path, "/models/")) {
		s.v2LeaseModels(w, r, lease, path)
		return
	}
	if strings.HasPrefix(path, "/p/") {
		piError(w, api, http.StatusForbidden, "permission_error", "Session lease does not allow provider selection")
		return
	}
	if strings.HasSuffix(path, "/count_tokens") || strings.HasSuffix(path, "/compact") {
		piError(w, api, http.StatusForbidden, "permission_error", "Session lease does not allow this operation")
		return
	}
	if r.Method != http.MethodPost || api == "" {
		piError(w, api, http.StatusNotFound, "not_found_error", "Unknown endpoint")
		return
	}
	if encoding := strings.TrimSpace(r.Header.Get("Content-Encoding")); encoding != "" && !strings.EqualFold(encoding, "identity") {
		piError(w, api, http.StatusUnsupportedMediaType, "invalid_request_error", "Compressed request bodies are not supported for session leases")
		return
	}
	legacyPath, ok := v2LeaseInferencePath(lease, api)
	if !ok {
		piError(w, api, http.StatusForbidden, "permission_error", "Session lease does not allow this protocol")
		return
	}
	probe := v2AdapterRequest(r, legacyPath)
	if !lease.allowsRequest(probe) {
		piError(w, api, http.StatusForbidden, "permission_error", "Session lease does not allow this operation")
		return
	}
	if probe.Body == nil || !strings.Contains(strings.ToLower(probe.Header.Get("Content-Type")), "json") {
		piError(w, api, http.StatusBadRequest, "invalid_request_error", "JSON request body is required")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(probe.Body, claudeCodeMaxBody+1))
	if err != nil {
		piError(w, api, http.StatusBadRequest, "invalid_request_error", "Request body could not be read")
		return
	}
	if len(raw) > claudeCodeMaxBody {
		piError(w, api, http.StatusRequestEntityTooLarge, "request_too_large", "Request too large")
		return
	}
	probe.Body = io.NopCloser(bytes.NewReader(raw))
	probe.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil }
	probe.ContentLength = int64(len(raw))
	if err := lease.validateRequestModel(probe); err != nil {
		piError(w, api, http.StatusForbidden, "permission_error", "Request model is outside the session lease")
		return
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(raw, &payload) != nil || payload == nil {
		piError(w, api, http.StatusBadRequest, "invalid_request_error", "Expected a JSON object")
		return
	}
	var modelID string
	if json.Unmarshal(payload["model"], &modelID) != nil || strings.TrimSpace(modelID) == "" {
		piError(w, api, http.StatusBadRequest, "invalid_request_error", "Request must contain a model")
		return
	}
	modelID = session.NormalizeModel(modelID)
	model, ok := s.v2LeaseModel(probe, lease, api, legacyPath, modelID)
	if !ok {
		piError(w, api, http.StatusForbidden, "permission_error", "Request model is outside the session lease")
		return
	}
	if payload["model"], err = json.Marshal(model.wireModel); err != nil {
		piError(w, api, http.StatusBadRequest, "invalid_request_error", "Invalid model")
		return
	}
	leaseRequest := probe.Clone(probe.Context())
	leaseRequest.Header.Set("X-Subrouter-Agent", lease.Agent)
	leaseRequest.Header.Set("X-Subrouter-Session", lease.SessionKey)
	leaseRequest.Header.Set("X-Subrouter-Account-ID", lease.AccountID)
	leaseRequest = leaseRequest.WithContext(withRecoveryBudget(leaseRequest.Context(), replayablePostMaxAttempts))
	resp := s.piAttempt(leaseRequest, model, payload)
	if !recoveryState(leaseRequest.Context()).started.Load() && resp.status >= 400 {
		resp.header.Del("X-Subrouter-Account-ID")
		resp.header.Set("X-Subrouter-No-Dispatch", "1")
	}
	piReply(w, api, resp)
}

func v2LeaseInferencePath(lease sessionLease, api string) (string, bool) {
	switch lease.Provider {
	case accounts.ProviderCodex:
		return "/responses", api == claudeCodeAPIResponses
	case accounts.ProviderClaude:
		return "/v1/messages", api == claudeCodeAPIMessages
	default:
		entry, ok := keyedProviderFor(lease.Provider)
		if !ok || entry.LeaseAPI != api || entry.LeasePath == "" {
			return "", false
		}
		return entry.LeasePath, true
	}
}

func (s Server) v2LeaseModel(r *http.Request, lease sessionLease, api, path, modelID string) (piModel, bool) {
	var route claudeCodeRoute
	switch lease.Provider {
	case accounts.ProviderCodex:
		if api != claudeCodeAPIResponses {
			return piModel{}, false
		}
		route = claudeCodeRoute{Name: "codex", API: api, MessagesPath: path, Codex: true, AuthMode: lease.AuthMode, AccountProvider: accounts.ProviderCodex}
	case accounts.ProviderClaude:
		if api != claudeCodeAPIMessages {
			return piModel{}, false
		}
		route = claudeCodeRoute{Name: "claude", API: api, MessagesPath: path, AuthMode: lease.AuthMode, AccountProvider: accounts.ProviderClaude}
	default:
		entry, ok := keyedProviderFor(lease.Provider)
		if !ok || entry.LeaseAPI != api || entry.LeasePath != path {
			return piModel{}, false
		}
		owner := entry.AccountProvider
		if owner == "" {
			owner = entry.Provider
		}
		route = claudeCodeRoute{Name: entry.PathPrefix, API: api, MessagesPath: entry.LeasePath, AuthMode: lease.AuthMode, AccountProvider: owner}
	}
	basePath, requestPath, ok := piOperationPaths(api)
	if !ok {
		return piModel{}, false
	}
	items, generation, err := s.accountPolicySnapshotContext(r.Context())
	if err != nil {
		return piModel{}, false
	}
	for index, item := range items {
		account := item.Account
		if !lease.allowsAccount(account) {
			continue
		}
		binding := piBinding{credential: usageStatusCredentialKey(account)}
		if index >= len(s.Accounts) {
			binding.owner = s.AccountRef
			binding.generation = generation
		}
		publicID, err := s.v2IDs.id(account)
		if err != nil {
			return piModel{}, false
		}
		binding.publicID = publicID
		allowed := piEligibility{piAccountIdentity(account): binding}
		return piModel{
			ID:         piCanonical(modelID),
			Name:       modelID,
			API:        api,
			BasePath:   basePath,
			Path:       requestPath,
			Operations: []string{"generate"},
			Settings:   map[string]any{},
			Aliases:    []string{},
			Version:    []int{},
			Quota:      []piQuota{},
			allowed:    allowed,
			route:      route,
			wireModel:  modelID,
		}, true
	}
	return piModel{}, false
}

func (s Server) v2LeaseModels(w http.ResponseWriter, r *http.Request, lease sessionLease, path string) {
	if lease.Provider != accounts.ProviderCodex || lease.AuthMode != accounts.AuthModeOAuth {
		piError(w, "", http.StatusForbidden, "permission_error", "Session lease does not allow model discovery")
		return
	}
	requestedID := ""
	if path != "/models" {
		requestedID = strings.TrimPrefix(path, "/models/")
		if requestedID == "" || strings.Contains(requestedID, "/") {
			piError(w, "", http.StatusNotFound, "not_found_error", "Unknown model")
			return
		}
	}
	if lease.Model != "" && requestedID != "" && piCanonical(requestedID) != piCanonical(lease.Model) {
		piError(w, "", http.StatusNotFound, "model_not_found", "Unknown model")
		return
	}
	query := url.Values{"client_version": {piCodexVersion}}
	probe := v2AdapterRequest(r, "/v1/models")
	probe.URL.RawQuery = query.Encode()
	probe.RequestURI = probe.URL.RequestURI()
	if !lease.allowsRequest(probe) || lease.validateRequestModel(probe) != nil {
		piError(w, "", http.StatusForbidden, "permission_error", "Session lease does not allow model discovery")
		return
	}
	started, finish, ok := s.beginClaudeCodeRequest(w, probe)
	if !ok {
		return
	}
	defer finish()
	started = v2AdapterRequest(started, path)
	started.URL.RawQuery = r.URL.RawQuery
	started.RequestURI = started.URL.RequestURI()
	s.v2LeaseCatalogResponse(w, started, lease, requestedID)
}

func (s Server) v2LeaseCatalogResponse(w http.ResponseWriter, r *http.Request, lease sessionLease, requestedID string) {
	var models []piModel
	var partial bool
	if requestedID == "" {
		models, partial = s.piCatalog(r)
	} else {
		models, partial = s.piCatalogForModel(r, requestedID)
	}
	models = slices.Clone(models)
	models = slices.DeleteFunc(models, func(model piModel) bool {
		if lease.Model != "" && piCanonical(model.ID) != piCanonical(lease.Model) {
			return true
		}
		return requestedID != "" && piCanonical(model.ID) != piCanonical(requestedID)
	})
	if len(models) == 0 && requestedID != "" {
		if partial {
			piError(w, "", http.StatusServiceUnavailable, "catalog_unavailable", "Model discovery incomplete")
		} else {
			piError(w, "", http.StatusNotFound, "model_not_found", "Unknown model")
		}
		return
	}
	items, _, err := s.accountPolicySnapshotContext(r.Context())
	if err != nil {
		piError(w, "", http.StatusServiceUnavailable, "api_error", "Cannot read account policy")
		return
	}
	items = slices.DeleteFunc(items, func(item accounts.AccountWithPolicy) bool { return !lease.allowsAccount(item.Account) })
	if len(items) == 0 {
		piError(w, "", http.StatusForbidden, "permission_error", "Session account is unavailable")
		return
	}
	now := time.Now().UTC()
	usage, err := s.piUsage(items, models, now)
	if err != nil {
		piError(w, "", http.StatusServiceUnavailable, "api_error", "Cannot read usage")
		return
	}
	if requestedID != "" {
		model := models[0]
		model.Quota = model.quota(usage)
		v2Snapshot(w, r, model, time.Time{})
		return
	}
	for i := range models {
		models[i].Quota = models[i].quota(usage)
	}
	v2Snapshot(w, r, map[string]any{"data": models, "partial": partial || piUsagePartial(usage)}, now)
}
