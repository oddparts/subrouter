package proxy

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/session"
)

func (s Server) v2AzureModels() map[string][]AzureCodexEndpoint {
	models := make(map[string][]AzureCodexEndpoint)
	if s.AzureCodex == nil {
		return models
	}
	for _, endpoint := range s.AzureCodex.Endpoints {
		if endpoint.provider() != "azure" || endpoint.APIKey == "" {
			continue
		}
		names := make(map[string]struct{})
		for _, name := range s.AzureCodex.Models {
			names[name] = struct{}{}
		}
		for name, deployment := range endpoint.Deployments {
			if name == AzureCodexDefaultDeploymentKey || deployment == "" {
				continue
			}
			names[name] = struct{}{}
		}
		for name := range names {
			if name != "" && !strings.Contains(name, "*") && s.AzureCodex.modelAllowed(name) {
				models[name] = append(models[name], endpoint)
			}
		}
	}
	return models
}

func (s Server) v2AzureConfigured() bool {
	return len(s.v2AzureModels()) != 0
}

func (s Server) v2AzureEndpointID(endpoint AzureCodexEndpoint) (string, error) {
	identity := endpoint.BaseURL.Host + "\x00" + endpoint.BaseURL.Path + "\x00" + endpoint.Name
	return s.v2IDs.id(accounts.Account{Provider: accounts.Provider("azure"), ID: identity})
}

func (s Server) v2AzureAccounts() ([]piAccount, error) {
	byID := make(map[string]piAccount)
	models := s.v2AzureModels()
	for _, model := range slices.Sorted(maps.Keys(models)) {
		for _, endpoint := range models[model] {
			id, err := s.v2AzureEndpointID(endpoint)
			if err != nil {
				return nil, err
			}
			row, found := byID[id]
			if !found {
				row = piAccount{
					piAccountInfo: piAccountInfo{ID: id, Pool: accounts.Provider("azure"), AuthMode: accounts.AuthModeAPIKey, State: "serving"},
					Windows:       []piWindow{},
					partial:       true,
				}
			}
			if len(row.Models) == 0 || row.Models[len(row.Models)-1] != model {
				row.Models = append(row.Models, model)
			}
			byID[id] = row
		}
	}
	rows := make([]piAccount, 0, len(byID))
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		rows = append(rows, byID[id])
	}
	return rows, nil
}

func (s Server) v2Azure(w http.ResponseWriter, r *http.Request) {
	const api = claudeCodeAPIResponses
	models := s.v2AzureModels()
	if len(models) == 0 {
		piError(w, "", http.StatusNotFound, "provider_not_found", "Unknown provider")
		return
	}
	if r.Method == http.MethodGet {
		rows := make([]piModel, 0, len(models))
		id := r.PathValue("id")
		for _, model := range slices.Sorted(maps.Keys(models)) {
			row := piModel{
				ID: model, Name: model, API: api, BasePath: "/p/azure", Path: "/p/azure/responses",
				Operations: []string{"generate"}, Settings: map[string]any{}, Family: "azure",
			}
			if model == id {
				v2Snapshot(w, r, row, time.Time{})
				return
			}
			rows = append(rows, row)
		}
		if id != "" {
			piError(w, "", http.StatusNotFound, "model_not_found", "Unknown model")
			return
		}
		v2Snapshot(w, r, map[string]any{"data": rows, "partial": false}, time.Now().UTC())
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != v2Base+"/p/azure/responses" {
		piError(w, api, http.StatusBadRequest, "unsupported_operation", "Azure supports POST /responses")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, claudeCodeMaxBody+1))
	if len(raw) > claudeCodeMaxBody {
		piError(w, api, http.StatusRequestEntityTooLarge, "request_too_large", "Request too large")
		return
	}
	if err == nil {
		raw, err = decodedJSONRequestBody(raw, r.Header.Get("Content-Encoding"), claudeCodeMaxBody)
	}
	model := azureCodexModel(raw)
	if err != nil || model == "" {
		piError(w, api, http.StatusBadRequest, "invalid_request_error", "Expected a JSON request with a model")
		return
	}
	endpoints := models[model]
	if len(endpoints) == 0 {
		piError(w, api, http.StatusNotFound, "model_not_found", "Unknown model")
		return
	}
	w = s.beginV2Receipt(w, r, model)
	defer finishV2Receipt(w)
	attempts := replayablePostMaxAttempts
	if subrouterNoRetryRequest(r) {
		attempts = 1
	}
	r = r.WithContext(withRecoveryBudget(r.Context(), attempts))
	resp := s.v2AzureResponse(r, raw, model, endpoints)
	piReply(w, api, resp)
}

func (s Server) v2AzureResponse(r *http.Request, raw []byte, model string, endpoints []AzureCodexEndpoint) *ccInnerResponse {
	const reason = "v2_explicit"
	ctx := r.Context()
	sessionKey := azureCodexSessionKeyFor("codex", session.ExtractRoutingID(r))
	start := azureCodexEndpointIndex(sessionKey, len(endpoints))
	// Azure errors can echo user input, so return them through the v2 error formatter.
	s.Logger = nil
	var last *ccInnerResponse
	for offset := range endpoints {
		if !recoveryBudgetAvailable(ctx) {
			break
		}
		endpoint := endpoints[(start+offset)%len(endpoints)]
		id, err := s.v2AzureEndpointID(endpoint)
		if err != nil {
			break
		}
		response, err := s.azureCodexEndpointResponse(r, endpoint, "/responses", raw, sessionKey, model)
		if err != nil {
			continue
		}
		if last != nil {
			last.close()
		}
		markUpstreamResponse(ctx, true)
		last = &ccInnerResponse{status: response.StatusCode, header: response.Header.Clone(), body: response.Body}
		if last.header == nil {
			last.header = make(http.Header)
		}
		last.header.Set("X-Subrouter-Account-ID", id)
		last.header.Del("X-Subrouter-Meter-Claude")
		last.header.Del("X-Subrouter-No-Dispatch")
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			deployment := endpoint.deployment(model)
			last.body = newAzureCodexCostBody(response.Body, s.AzureCodex.CostLogPath, azureCodexCostRecord{
				Endpoint: endpoint.Name, Model: model, Deployment: deployment, Reason: reason, Status: response.StatusCode,
			}, nil)
			last.estimateV2Cost = func(actual string, tokens tokenUsage) []v2CalibrationDebit {
				if actual == "" {
					actual = deployment
				}
				return v2AzureEstimate(actual, tokens)
			}
			last.v2PriceSchedule = true
			return last
		}
		if last.status < 400 {
			last.status = http.StatusBadGateway
		}
		if !azureCodexPoolFailed(last.status) {
			break
		}
		last.body = io.NopCloser(bytes.NewReader(last.readAll()))
	}
	if last != nil {
		return last
	}
	header := make(http.Header)
	if !recoveryState(ctx).started.Load() {
		header.Set("X-Subrouter-No-Dispatch", "1")
	}
	return &ccInnerResponse{status: http.StatusBadGateway, header: header, body: http.NoBody}
}

func v2AzureEstimate(model string, tokens tokenUsage) []v2CalibrationDebit {
	if azureCodexPriceFor(model).input == 0 || tokens.InputTokens < 0 || tokens.OutputTokens < 0 ||
		tokens.CachedInputTokens < 0 || tokens.CachedInputTokens > tokens.InputTokens {
		return nil
	}
	usage := azureCodexUsage{
		InputTokens: int(tokens.InputTokens), CachedTokens: int(tokens.CachedInputTokens), OutputTokens: int(tokens.OutputTokens),
	}
	return []v2CalibrationDebit{{WindowID: "api_credit", Unit: "usd", Amount: usage.costUSD(model), Source: "price_schedule"}}
}
