package proxy

import (
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

type v2ProviderScope struct {
	ID             string             `json:"id"`
	Kind           string             `json:"kind"`
	Family         string             `json:"family"`
	BasePath       string             `json:"base_path"`
	Protocols      []string           `json:"protocols"`
	NativeCoverage string             `json:"native_coverage"`
	accounts       []accounts.Account `json:"-"`
}

type v2ProviderSpec struct {
	scope      v2ProviderScope
	provider   accounts.Provider
	authMode   accounts.AuthMode
	qwenFamily bool
}

func v2ProviderSpecs() []v2ProviderSpec {
	specs := []v2ProviderSpec{
		{scope: v2ProviderScope{ID: "qwen", Kind: "family", Family: "qwen"}, provider: accounts.ProviderQwen, qwenFamily: true},
		{scope: v2ProviderScope{ID: "qwen-oauth", Kind: "backend", Family: "qwen"}, provider: accounts.ProviderQwenOAuth},
		{scope: v2ProviderScope{ID: "qwen-token", Kind: "backend", Family: "qwen"}, provider: accounts.ProviderQwenToken},
		{scope: v2ProviderScope{ID: "qwen-coding", Kind: "backend", Family: "qwen"}, provider: accounts.ProviderQwen},
		{scope: v2ProviderScope{ID: "codex", Kind: "standalone", Family: "codex"}, provider: accounts.ProviderCodex, authMode: accounts.AuthModeOAuth},
		{scope: v2ProviderScope{ID: "openai", Kind: "standalone", Family: "openai"}, provider: accounts.ProviderCodex, authMode: accounts.AuthModeAPIKey},
		{scope: v2ProviderScope{ID: "claude", Kind: "standalone", Family: "claude"}, provider: accounts.ProviderClaude},
		{scope: v2ProviderScope{ID: "antigravity", Kind: "standalone", Family: "antigravity"}, provider: accounts.ProviderAntigravity},
	}
	for _, entry := range keyedProviders() {
		switch entry.Provider {
		case accounts.ProviderQwen, accounts.ProviderQwenOAuth, accounts.ProviderQwenToken, accounts.ProviderQwenAnthropic:
			continue
		}
		id := string(entry.Provider)
		family := string(entry.Provider.Family())
		kind := "standalone"
		if family != id {
			kind = "backend"
		}
		specs = append(specs, v2ProviderSpec{scope: v2ProviderScope{ID: id, Kind: kind, Family: family}, provider: entry.Provider})
	}
	return specs
}

func (spec v2ProviderSpec) matches(a accounts.Account) bool {
	p := accountProviderOrCodex(a)
	if spec.qwenFamily {
		return p.Family() == accounts.ProviderQwen
	}
	if p != spec.provider && accountProviderFor(p) != spec.provider {
		return false
	}
	return spec.authMode == "" || a.AuthMode == spec.authMode
}

func v2ProtocolsFor(spec v2ProviderSpec, rows []accounts.Account) []string {
	protocols := []string{}
	add := func(api string) {
		if !slices.Contains(protocols, api) {
			protocols = append(protocols, api)
		}
	}
	for _, a := range rows {
		switch spec.scope.ID {
		case "codex", "openai":
			add(claudeCodeAPIResponses)
		case "claude":
			add(claudeCodeAPIMessages)
		case "kimi":
			add(claudeCodeAPIChat)
			add(claudeCodeAPIMessages)
		case "qwen-token":
			add(claudeCodeAPIChat)
			add(claudeCodeAPIMessages)
		case "qwen":
			add(claudeCodeAPIChat)
			if accountProviderFor(a.Provider) == accounts.ProviderQwenToken {
				add(claudeCodeAPIMessages)
			}
		case "antigravity":
		default:
			if entry, ok := keyedProviderFor(spec.provider); ok && entry.LeaseAPI != "" {
				add(entry.LeaseAPI)
			}
		}
	}
	return protocols
}

func v2ProviderScopes(available []accounts.Account) []v2ProviderScope {
	var scopes []v2ProviderScope
	for _, spec := range v2ProviderSpecs() {
		members := make([]accounts.Account, 0)
		for _, a := range available {
			if spec.matches(a) {
				members = append(members, a)
			}
		}
		if len(members) == 0 {
			continue
		}
		spec.scope.BasePath = "/p/" + spec.scope.ID
		spec.scope.accounts = members
		spec.scope.Protocols = v2ProtocolsFor(spec, members)
		spec.scope.NativeCoverage = "partial"
		if len(spec.scope.Protocols) == 0 {
			spec.scope.NativeCoverage = "unavailable"
		}
		scopes = append(scopes, spec.scope)
	}
	sort.Slice(scopes, func(i, j int) bool { return scopes[i].ID < scopes[j].ID })
	return scopes
}

func (s Server) v2ProviderScopes(r *http.Request) ([]v2ProviderScope, error) {
	items, _, err := s.accountPolicySnapshotContext(r.Context())
	if err != nil {
		return nil, err
	}
	available := make([]accounts.Account, 0, len(items))
	now := time.Now()
	for _, item := range items {
		if item.Policy.AvailableAt(now) {
			available = append(available, item.Account)
		}
	}
	scopes := v2ProviderScopes(available)
	if s.v2AzureConfigured() {
		scopes = append(scopes, v2ProviderScope{ID: "azure", Family: "azure", Kind: "standalone", BasePath: "/p/azure", Protocols: []string{claudeCodeAPIResponses}, NativeCoverage: "partial"})
	}
	if s.Bedrock != nil && s.Bedrock.configured() {
		scopes = append(scopes, v2ProviderScope{ID: "bedrock", Family: "bedrock", Kind: "standalone", BasePath: "/p/bedrock", Protocols: []string{}, NativeCoverage: "unavailable"})
	}
	slices.SortFunc(scopes, func(a, b v2ProviderScope) int { return strings.Compare(a.ID, b.ID) })
	return scopes, nil
}

func (s Server) v2ProviderForRequest(r *http.Request) (v2ProviderScope, bool, error) {
	provider := r.PathValue("provider")
	if provider == "" {
		return v2ProviderScope{}, false, nil
	}
	scopes, err := s.v2ProviderScopes(r)
	if err != nil {
		return v2ProviderScope{}, false, err
	}
	for _, scope := range scopes {
		if scope.ID == provider {
			return scope, true, nil
		}
	}
	return v2ProviderScope{}, false, nil
}

func (s Server) v2Providers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		piError(w, "", http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	scopes, err := s.v2ProviderScopes(r)
	if err != nil {
		piError(w, "", http.StatusServiceUnavailable, "api_error", "Cannot read provider scope")
		return
	}
	provider := r.PathValue("provider")
	if provider != "" {
		for _, scope := range scopes {
			if scope.ID == provider {
				writeJSON(w, scope)
				return
			}
		}
		piError(w, "", http.StatusNotFound, "provider_not_found", "Unknown provider")
		return
	}
	writeJSON(w, map[string]any{"data": scopes})
}

func v2ProviderRoute(scope v2ProviderScope, route claudeCodeRoute, api string) (claudeCodeRoute, bool) {
	if !slices.Contains(scope.Protocols, api) {
		return claudeCodeRoute{}, false
	}
	probe := accounts.Account{Provider: route.AccountProvider, AuthMode: route.AuthMode}
	if probe.AuthMode == "" {
		switch route.AccountProvider {
		case accounts.ProviderClaude, accounts.ProviderCodex:
			probe.AuthMode = accounts.AuthModeOAuth
		default:
			probe.AuthMode = accounts.AuthModeAPIKey
		}
	}
	specMatches := false
	for _, spec := range v2ProviderSpecs() {
		if spec.scope.ID == scope.ID && spec.matches(probe) {
			specMatches = true
			break
		}
	}
	if !specMatches {
		return claudeCodeRoute{}, false
	}
	if scope.ID == "qwen" && api == claudeCodeAPIMessages && accountProviderFor(route.AccountProvider) != accounts.ProviderQwenToken {
		return claudeCodeRoute{}, false
	}
	if api == claudeCodeAPIResponses && route.AccountProvider != accounts.ProviderCodex {
		return claudeCodeRoute{}, false
	}
	if api == claudeCodeAPIMessages && route.AccountProvider != accounts.ProviderClaude && route.AccountProvider.Family() != accounts.ProviderQwen && route.AccountProvider != accounts.ProviderKimi {
		return claudeCodeRoute{}, false
	}
	if api == claudeCodeAPIChat && route.AccountProvider == accounts.ProviderClaude {
		return claudeCodeRoute{}, false
	}
	selected := route
	selected.API = api
	switch api {
	case claudeCodeAPIChat:
		segment := v2ProviderTransportSegment(scope.ID, route)
		selected.MessagesPath = "/" + segment + "/v1/chat/completions"
		selected.ListPaths = []string{"/" + segment + "/v1/models"}
		if scope.ID == "qwen" {
			selected.Name = "qwen"
			selected.AccountProvider = accounts.ProviderQwen
			selected.AuthMode = ""
		}
	case claudeCodeAPIMessages:
		switch scope.ID {
		case "qwen-token", "qwen":
			selected.MessagesPath = "/qwen-anthropic/v1/messages"
			selected.ListPaths = []string{"/qwen-anthropic/v1/models"}
		case "kimi":
			selected.MessagesPath = "/kimi/v1/messages"
			selected.ListPaths = []string{"/kimi/v1/models"}
		default:
			if entry, ok := keyedProviderFor(selected.AccountProvider); ok && entry.LeaseAPI == claudeCodeAPIMessages {
				selected.MessagesPath = entry.LeasePath
				selected.ListPaths = []string{strings.TrimSuffix(entry.LeasePath, "/messages") + "/models"}
			} else {
				selected.MessagesPath = "/v1/messages"
				selected.ListPaths = []string{"/v1/models"}
			}
		}
	case claudeCodeAPIResponses:
		selected.MessagesPath = "/v1/responses"
		if selected.AuthMode == accounts.AuthModeOAuth {
			selected.ListPaths = []string{"/v1/models?client_version=" + piCodexVersion}
		} else {
			selected.ListPaths = []string{"/v1/models"}
		}
	}
	return selected, true
}

func v2ProviderDefaultAPI(scope v2ProviderScope) string {
	for _, preferred := range []string{claudeCodeAPIChat, claudeCodeAPIResponses, claudeCodeAPIMessages} {
		if slices.Contains(scope.Protocols, preferred) {
			return preferred
		}
	}
	return ""
}

func v2CatalogScopeKey(r *http.Request, api string) string {
	return r.PathValue("provider") + "\x00" + api
}

func v2ProviderTransportSegment(provider string, route claudeCodeRoute) string {
	if provider == "qwen" {
		return "qwen"
	}
	if provider == "qwen-coding" {
		return "qwen"
	}
	if route.Name != "" {
		return route.Name
	}
	return provider
}

func v2ProviderOperationPaths(provider, api string) (base, path string, ok bool) {
	base = "/p/" + provider
	switch api {
	case claudeCodeAPIChat:
		return base, base + "/chat/completions", true
	case claudeCodeAPIResponses:
		return base, base + "/responses", true
	case claudeCodeAPIMessages:
		return base, base + "/v1/messages", true
	default:
		return "", "", false
	}
}

func v2CatalogAPI(r *http.Request) (string, bool) {
	if r.PathValue("provider") == "" {
		return "", true
	}
	if r.Method == http.MethodGet {
		api := r.URL.Query().Get("api")
		if api == "" {
			return "", true
		}
		_, _, ok := piOperationPaths(api)
		return api, ok
	}
	path := strings.TrimPrefix(r.URL.Path, v2Base+"/p/"+r.PathValue("provider"))
	switch path {
	case "/chat/completions":
		return claudeCodeAPIChat, true
	case "/responses", "/responses/compact":
		return claudeCodeAPIResponses, true
	case "/v1/messages", "/v1/messages/count_tokens":
		return claudeCodeAPIMessages, true
	default:
		return "", false
	}
}
