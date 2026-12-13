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

func v2ProtocolsFor(rows []accounts.Account) []string {
	protocols := []string{}
	add := func(api string) {
		if !slices.Contains(protocols, api) {
			protocols = append(protocols, api)
		}
	}
	for _, a := range rows {
		for _, api := range v2ProviderAPIs(a.Provider) {
			add(api)
		}
	}
	return protocols
}

func v2ProviderAPIs(provider accounts.Provider) []string {
	provider = accountProviderFor(accountProviderOrCodex(accounts.Account{Provider: provider}))
	switch provider {
	case accounts.ProviderCodex:
		return []string{claudeCodeAPIResponses}
	case accounts.ProviderClaude:
		return []string{claudeCodeAPIMessages}
	case accounts.ProviderAntigravity:
		return []string{}
	case accounts.ProviderKimi:
		return []string{claudeCodeAPIChat, claudeCodeAPIMessages}
	case accounts.ProviderQwen:
		return []string{claudeCodeAPIChat}
	case accounts.ProviderQwenToken:
		return []string{claudeCodeAPIChat, claudeCodeAPIMessages}
	default:
		if entry, ok := keyedProviderFor(provider); ok && entry.LeaseAPI != "" {
			return []string{entry.LeaseAPI}
		}
		return []string{}
	}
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
		spec.scope.Protocols = v2ProtocolsFor(members)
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
	spec, ok := v2ProviderSpecFor(scope.ID)
	if !ok || !spec.matches(probe) || !slices.Contains(v2ProviderAPIs(route.AccountProvider), api) {
		return claudeCodeRoute{}, false
	}
	selected := route
	selected.API = api
	switch api {
	case claudeCodeAPIChat:
		if route.API != api || route.MessagesPath == "" {
			messagePath, listPath := v2ProviderChatPath(scope.ID, route)
			selected.MessagesPath = messagePath
			selected.ListPaths = []string{listPath}
		}
		if scope.ID == "qwen" {
			selected.Name = "qwen"
			selected.AccountProvider = accounts.ProviderQwen
			selected.AuthMode = ""
		}
	case claudeCodeAPIMessages:
		path, ok := v2ProviderNativePath(route.AccountProvider, api)
		if !ok {
			return claudeCodeRoute{}, false
		}
		selected.MessagesPath = path
		selected.ListPaths = []string{strings.TrimSuffix(path, "/messages") + "/models"}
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

func v2ProviderSpecFor(id string) (v2ProviderSpec, bool) {
	for _, spec := range v2ProviderSpecs() {
		if spec.scope.ID == id {
			return spec, true
		}
	}
	return v2ProviderSpec{}, false
}

func v2ProviderNativePath(provider accounts.Provider, api string) (string, bool) {
	provider = accountProviderFor(accountProviderOrCodex(accounts.Account{Provider: provider}))
	if api == claudeCodeAPIMessages && provider == accounts.ProviderClaude {
		return "/v1/messages", true
	}
	for _, entry := range keyedProviders() {
		owner := entry.AccountProvider
		if owner == "" {
			owner = entry.Provider
		}
		if owner == provider && entry.LeaseAPI == api && entry.LeasePath != "" {
			return entry.LeasePath, true
		}
	}
	return "", false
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
	if entry, ok := keyedProviderFor(accountProviderOrCodex(accounts.Account{Provider: route.AccountProvider})); ok && entry.PathPrefix != "" {
		return entry.PathPrefix
	}
	if route.Name != "" {
		return route.Name
	}
	return provider
}

func v2ProviderChatPath(provider string, route claudeCodeRoute) (string, string) {
	if provider == "" && route.AccountProvider.Family() == accounts.ProviderQwen {
		provider = "qwen"
	}
	segment := v2ProviderTransportSegment(provider, route)
	return "/" + segment + "/v1/chat/completions", "/" + segment + "/v1/models"
}

func piAutomaticRoute(route claudeCodeRoute) claudeCodeRoute {
	if route.AccountProvider.Family() != accounts.ProviderQwen {
		return route
	}
	route.Name = "qwen"
	route.AccountProvider = accounts.ProviderQwen
	route.AuthMode = ""
	route.API = claudeCodeAPIChat
	messagePath, listPath := v2ProviderChatPath("", route)
	route.MessagesPath = messagePath
	route.ListPaths = []string{listPath}
	return route
}

func v2ProviderOperationPaths(provider, api string) (base, path string, ok bool) {
	base = "/p/" + provider
	suffix, ok := piOperationSuffix(api)
	if !ok {
		return "", "", false
	}
	return base, base + suffix, true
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
	api := v2Match(r).api
	return api, api != ""
}

func (route claudeCodeRoute) transportProvider() accounts.Provider {
	if route.AccountProvider == accounts.ProviderQwenToken && route.API == claudeCodeAPIMessages {
		return accounts.ProviderQwenAnthropic
	}
	return route.AccountProvider
}
