package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

const (
	googleCatalogTimeout  = 8 * time.Second
	googleCatalogMaxBytes = 4 << 20
	googleCatalogMaxPages = 8
	googleCatalogMaxRows  = 4096
)

var googleModelIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func (s Server) googleAccountCatalog(ctx context.Context, a accounts.Account) ([]map[string]any, bool) {
	base := s.GeminiUpstream
	method, path := http.MethodGet, "/v1beta/models"
	if a.Provider == accounts.ProviderAntigravity {
		if a.AuthMode != accounts.AuthModeOAuth {
			return nil, false
		}
		var err error
		a, err = s.refreshAccount(ctx, a)
		if err != nil {
			return nil, false
		}
		base = s.AntigravityUpstream
		method, path = http.MethodPost, "/v1internal:fetchAvailableModels"
	} else if a.Provider != accounts.ProviderGemini || a.AuthMode != accounts.AuthModeAPIKey {
		return nil, false
	}
	if base == nil || strings.TrimSpace(a.Token) == "" {
		return nil, false
	}
	endpoint := *base
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + path
	endpoint.RawPath = ""

	ctx, cancel := context.WithTimeout(ctx, googleCatalogTimeout)
	defer cancel()
	client := &http.Client{
		Transport:     s.transport(),
		Timeout:       googleCatalogTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var rows []map[string]any
	pageToken := ""
	for page := 0; page < googleCatalogMaxPages; page++ {
		endpointCopy := endpoint
		if a.Provider == accounts.ProviderGemini && pageToken != "" {
			query := endpointCopy.Query()
			query.Set("pageToken", pageToken)
			endpointCopy.RawQuery = query.Encode()
		}
		var body io.Reader
		if method == http.MethodPost {
			body = bytes.NewBufferString(`{}`)
		}
		req, err := http.NewRequestWithContext(ctx, method, endpointCopy.String(), body)
		if err != nil {
			return nil, false
		}
		req.Header.Set("Accept", "application/json")
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", a.AuthorizationHeader())
		} else {
			req.Header.Set("X-Goog-Api-Key", a.Token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, false
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, googleCatalogMaxBytes+1))
		_ = resp.Body.Close()
		if readErr != nil || len(data) > googleCatalogMaxBytes || resp.StatusCode != http.StatusOK {
			return nil, false
		}
		parsed, next, ok := parseGoogleCatalogPage(data, a.Provider)
		if !ok || len(rows)+len(parsed) > googleCatalogMaxRows {
			return nil, false
		}
		rows = append(rows, parsed...)
		if a.Provider == accounts.ProviderAntigravity || next == "" {
			return rows, true
		}
		if next == pageToken || page == googleCatalogMaxPages-1 {
			return nil, false
		}
		pageToken = next
	}
	return nil, false
}

func parseGoogleCatalogPage(data []byte, provider accounts.Provider) ([]map[string]any, string, bool) {
	if provider == accounts.ProviderAntigravity {
		return parseAntigravityCatalogPage(data)
	}
	var envelope struct {
		Models        []json.RawMessage `json:"models"`
		NextPageToken string            `json:"nextPageToken"`
	}
	if json.Unmarshal(data, &envelope) != nil || envelope.Models == nil {
		return nil, "", false
	}
	rows := make([]map[string]any, 0, len(envelope.Models))
	for _, raw := range envelope.Models {
		var model struct {
			Name                       string   `json:"name"`
			DisplayName                string   `json:"displayName"`
			InputTokenLimit            int      `json:"inputTokenLimit"`
			OutputTokenLimit           int      `json:"outputTokenLimit"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
			InputModalities            []string `json:"inputModalities"`
			SupportedInputModalities   []string `json:"supportedInputModalities"`
		}
		if json.Unmarshal(raw, &model) != nil || !containsString(model.SupportedGenerationMethods, "generateContent") {
			continue
		}
		id := strings.TrimPrefix(model.Name, "models/")
		if !googleModelIDPattern.MatchString(id) || !strings.HasPrefix(id, "gemini-") {
			continue
		}
		row := map[string]any{"id": id}
		if model.DisplayName != "" {
			row["display_name"] = model.DisplayName
		}
		if model.InputTokenLimit > 0 {
			row["context_window"] = float64(model.InputTokenLimit)
		}
		if model.OutputTokenLimit > 0 {
			row["max_output_tokens"] = float64(model.OutputTokenLimit)
		}
		modalities := model.InputModalities
		if len(modalities) == 0 {
			modalities = model.SupportedInputModalities
		}
		if modalities != nil {
			row["supports_image_in"] = containsString(modalities, "IMAGE")
		}
		rows = append(rows, row)
	}
	return rows, envelope.NextPageToken, true
}

func parseAntigravityCatalogPage(data []byte) ([]map[string]any, string, bool) {
	var envelope struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	if json.Unmarshal(data, &envelope) != nil || envelope.Models == nil {
		return nil, "", false
	}
	rows := make([]map[string]any, 0, len(envelope.Models))
	for id, raw := range envelope.Models {
		if !googleModelIDPattern.MatchString(id) || !strings.HasPrefix(id, "gemini-") || !usableAntigravityModelID(id) {
			continue
		}
		var model struct {
			DisplayName      string `json:"displayName"`
			SupportsImages   bool   `json:"supportsImages"`
			SupportsThinking bool   `json:"supportsThinking"`
			MaxTokens        int    `json:"maxTokens"`
			MaxOutputTokens  int    `json:"maxOutputTokens"`
			ThinkingLevel    string `json:"thinkingLevel"`
		}
		if json.Unmarshal(raw, &model) != nil {
			continue
		}
		row := map[string]any{"id": id}
		if model.DisplayName != "" {
			row["display_name"] = model.DisplayName
		}
		if model.MaxTokens > 0 {
			row["context_window"] = float64(model.MaxTokens)
		}
		if model.MaxOutputTokens > 0 {
			row["max_output_tokens"] = float64(model.MaxOutputTokens)
		}
		row["supports_image_in"] = model.SupportsImages
		if model.SupportsThinking {
			levels := []any{map[string]any{"effort": "off"}, map[string]any{"effort": "on"}}
			if model.ThinkingLevel != "" {
				levels = []any{map[string]any{"effort": strings.ToLower(model.ThinkingLevel)}}
			}
			row["supported_reasoning_levels"] = levels
		}
		rows = append(rows, row)
	}
	return rows, "", true
}

func usableAntigravityModelID(id string) bool {
	lower := strings.ToLower(id)
	for _, excluded := range []string{"-orchestrator", "-tiered", "-sonar", "-worker-", "partner", "-internal"} {
		if strings.Contains(lower, excluded) {
			return false
		}
	}
	return true
}

func containsString(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}
