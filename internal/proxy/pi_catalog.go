package proxy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

const piCodexVersion = "0.177.3"

type piCatalogCache struct {
	mu               sync.Mutex
	scopeKey         string
	expires          time.Time
	unknownRefreshAt time.Time
	models           []piModel
	partial          bool
}

func piCacheCanServe(cache *piCatalogCache, now time.Time, requestedID string) bool {
	if !now.Before(cache.expires) {
		return false
	}
	if requestedID == "" || slices.ContainsFunc(cache.models, func(model piModel) bool { return model.ID == requestedID }) {
		return true
	}
	return now.Sub(cache.unknownRefreshAt) < 3*time.Second
}

type piEligibilityKey struct{}
type piEligibility map[string]piBinding

type piBinding struct {
	provider   accounts.Provider
	auth       accounts.AuthMode
	owner      *AccountRef
	generation uint64
	credential string
	publicID   string
	model      string
}

func (e piEligibility) has(key string) bool { _, ok := e[key]; return ok }

func (e piEligibility) accepts(a accounts.Account) bool {
	binding, ok := e[piAccountIdentity(a)]
	if !ok {
		return false
	}
	if binding.owner == nil {
		return binding.credential == usageStatusCredentialKey(a)
	}
	ref := binding.owner
	ref.mu.RLock()
	defer ref.mu.RUnlock()
	if ref.accountGeneration != binding.generation {
		return false
	}
	// In-place OAuth refresh changes the credential revision. Re-enrollment changes the generation.
	for _, current := range ref.accounts {
		if current.ID == a.ID && accountProviderFor(accountProviderOrCodex(current)) == accountProviderFor(accountProviderOrCodex(a)) {
			return current.CredentialIdentity() == a.CredentialIdentity() && (current.AuthMode == accounts.AuthModeOAuth || binding.credential == usageStatusCredentialKey(current))
		}
	}
	return false
}

type piModel struct {
	ID         string         `json:"id"`
	Name       string         `json:"display_name"`
	API        string         `json:"api"`
	BasePath   string         `json:"base_path"`
	Path       string         `json:"path"`
	Operations []string       `json:"operations"`
	Context    int            `json:"context_window"`
	Output     int            `json:"max_output_tokens"`
	Images     bool           `json:"images"`
	Thinking   []string       `json:"thinking_levels"`
	Settings   map[string]any `json:"settings"`
	Family     string         `json:"family"`
	Version    []int          `json:"version"`
	Created    *string        `json:"created_at"`
	Aliases    []string       `json:"aliases"`
	Quota      []piQuota      `json:"quota"`

	Profile *piModelProfile `json:"profile,omitempty"`
	Pricing []piModelPrice  `json:"pricing,omitempty"`
	Effort  *piModelEffort  `json:"effort,omitempty"`

	observedAt   time.Time
	allowed      piEligibility
	route        claudeCodeRoute
	wireModel    string
	nameFallback bool
}

func (m piModel) MarshalJSON() ([]byte, error) {
	type plain piModel
	var contextWindow, output *int
	if m.Context > 0 {
		contextWindow = &m.Context
	}
	if m.Output > 0 {
		output = &m.Output
	}
	if m.Operations == nil {
		m.Operations = []string{}
	}
	if m.Thinking == nil {
		m.Thinking = []string{}
	}
	if m.Aliases == nil {
		m.Aliases = []string{}
	}
	if m.Version == nil {
		m.Version = []int{}
	}
	if m.Quota == nil {
		m.Quota = []piQuota{}
	}
	return json.Marshal(struct {
		plain
		ContextWindow *int `json:"context_window"`
		OutputTokens  *int `json:"max_output_tokens"`
	}{plain(m), contextWindow, output})
}

func piCanonical(id string) string {
	return v2CanonicalModelID("qwen", id)
}

func piOperationPaths(api string) (base, path string, ok bool) {
	suffix, ok := piOperationSuffix(api)
	if !ok {
		return "", "", false
	}
	base = "/c/openai"
	if api == claudeCodeAPIMessages {
		base = "/c/anthropic"
	}
	return base, base + suffix, true
}

func piOperationSuffix(api string) (string, bool) {
	switch api {
	case claudeCodeAPIChat:
		return "/chat/completions", true
	case claudeCodeAPIResponses:
		return "/responses", true
	case claudeCodeAPIMessages:
		return "/v1/messages", true
	default:
		return "", false
	}
}

func piOperations(route claudeCodeRoute) []string {
	operations := []string{"generate"}
	if route.API == claudeCodeAPIMessages && route.AccountProvider == accounts.ProviderClaude {
		operations = append(operations, "count_tokens")
	}
	if route.API == claudeCodeAPIResponses && route.AccountProvider == accounts.ProviderCodex && route.AuthMode == accounts.AuthModeOAuth {
		operations = append(operations, "compact")
	}
	return operations
}

func piKnownLimit(primary, fallback int) int {
	if primary > 0 {
		return primary
	}
	return max(0, fallback)
}

func piCreatedAt(row map[string]any) *string {
	value, ok := row["created_at"].(string)
	if !ok || value == "" {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil
	}
	formatted := parsed.UTC().Format(time.RFC3339)
	return &formatted
}

func piMetadata(row map[string]any, route claudeCodeRoute, id string) piModel {
	facts := claudeCodeCatalogFacts(row)
	n := func(key string) int { v, _ := row[key].(float64); return max(0, int(v)) }
	family, version, _, _ := ccFamily(id)
	base, path, _ := piOperationPaths(route.API)
	name := stringField(row, "display_name")
	m := piModel{
		ID: id, Name: cmp.Or(name, id), API: route.API, nameFallback: name == "",
		BasePath: base, Path: path, Operations: piOperations(route),
		Context: piKnownLimit(facts.Window, cmp.Or(n("context_window"), n("max_context_window"), n("max_input_tokens"), n("context_length"))),
		Output:  piKnownLimit(cmp.Or(n("max_output_tokens"), n("max_tokens")), 0),
		Family:  cmp.Or(family, id), Version: version, Created: piCreatedAt(row),
		Thinking: slices.Clone(facts.Efforts), Settings: map[string]any{}, Aliases: []string{}, Quota: []piQuota{},
		allowed: piEligibility{},
	}
	if m.API == claudeCodeAPIChat {
		m.Settings["supportsDeveloperRole"] = false
	}
	switch route.AccountProvider.Family() {
	case accounts.ProviderClaude:
		m.Images = true
		m.Output = piKnownLimit(m.Output, 64000)
	case accounts.ProviderCodex:
		if route.AuthMode == accounts.AuthModeOAuth {
			m.Thinking = slices.DeleteFunc(m.Thinking, func(level string) bool { return !piCodexEffortSupported(level) })
			m.Context = piKnownLimit(n("max_context_window"), m.Context)
			m.Images = true
			m.Output = piKnownLimit(m.Output, 128000)
			m.Settings["body"] = map[string]any{"store": false}
		}
	case accounts.ProviderKimi:
		m.Output = piKnownLimit(m.Output, 131072)
		if id == "k3" {
			m.Context = min(piKnownLimit(m.Context, 262144), 262144)
		}
	case accounts.ProviderQwen:
		if strings.HasPrefix(id, "qwen") {
			m.Output = piKnownLimit(m.Output, 131072)
			m.Settings["thinkingFormat"] = "qwen"
			m.Settings["supportsReasoningEffort"] = false
			m.Thinking = []string{"off", "on"}
		}
	}
	if facts.Images != nil {
		m.Images = *facts.Images
	}
	return m
}

func (m *piModel) merge(other piModel) {
	if m.nameFallback && !other.nameFallback {
		m.Name, m.nameFallback = other.Name, false
	}
	m.Context = piMinKnown(m.Context, other.Context)
	m.Output = piMinKnown(m.Output, other.Output)
	m.Images = m.Images && other.Images
	m.Thinking = slices.DeleteFunc(m.Thinking, func(level string) bool { return !slices.Contains(other.Thinking, level) })
}

func piMinKnown(a, b int) int {
	if a <= 0 || b <= 0 {
		return 0
	}
	return min(a, b)
}

func piCanShareEligibility(first, next claudeCodeRoute) bool {
	if first.Name == googleRouteName && next.Name == googleRouteName {
		return true
	}
	if first.AccountProvider.Family() != next.AccountProvider.Family() || first.API != next.API {
		return false
	}
	if first.AccountProvider.Family() == accounts.ProviderQwen {
		return true
	}
	return first.AccountProvider == next.AccountProvider && first.AuthMode == next.AuthMode
}

func piAccountIdentity(a accounts.Account) string {
	return selectacct.ScoreKey(accountProviderFor(accountProviderOrCodex(a)), a.ID)
}

func piNextPage(path, afterID string) string {
	parsed, err := url.Parse(path)
	if err != nil {
		return path
	}
	query := parsed.Query()
	query.Set("after_id", afterID)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func piCatalogListPath(route claudeCodeRoute) string {
	if len(route.ListPaths) == 0 {
		return ""
	}
	path := route.ListPaths[0]
	if !route.Codex || route.AuthMode != accounts.AuthModeOAuth {
		return path
	}
	parsed, err := url.Parse(path)
	if err != nil {
		return path
	}
	query := parsed.Query()
	query.Set("client_version", piCodexVersion)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// Each catalog belongs to one credential. Never infer entitlement from a sibling account.
func (s Server) piAccountCatalog(r *http.Request, route claudeCodeRoute, accountID string) ([]map[string]any, bool) {
	header := claudeCodeInnerHeader(r, route)
	header.Set("X-Subrouter-Account-ID", accountID)
	header.Set("Accept", "application/json")
	if route.Codex {
		header.Set("User-Agent", "codex_cli_rs/"+piCodexVersion)
	}
	if route.API == claudeCodeAPIMessages {
		header.Set("Anthropic-Version", "2023-06-01")
	}
	firstPath := piCatalogListPath(route)
	if firstPath == "" {
		return nil, false
	}
	path := firstPath
	var rows []map[string]any
	for page := 0; page < claudeCodeMaxPages; page++ {
		resp := s.providerRequest(claudeCodeBackendRequest(r, route), route, http.MethodGet, path, header.Clone(), nil)
		raw, ok := readClaudeCodeCatalog(resp)
		var list struct {
			Data   []map[string]any
			Models []map[string]any
			More   bool   `json:"has_more"`
			Last   string `json:"last_id"`
		}
		if !ok || resp.status != http.StatusOK || json.Unmarshal(raw, &list) != nil || list.Data == nil && list.Models == nil {
			return nil, false
		}
		rows = append(rows, list.Data...)
		rows = append(rows, list.Models...)
		if len(rows) > claudeCodeMaxFacts {
			return nil, false
		}
		if !list.More {
			return rows, true
		}
		if list.Last == "" {
			return nil, false
		}
		path = piNextPage(firstPath, list.Last)
	}
	return nil, false
}

func (s Server) piCatalog(r *http.Request) ([]piModel, bool) {
	return s.piCatalogRequest(r, "")
}

func (s Server) piCatalogForModel(r *http.Request, requestedID string) ([]piModel, bool) {
	return s.piCatalogRequest(r, requestedID)
}

func (s Server) piCachedCatalog(r *http.Request) ([]piModel, bool) {
	scope := s.claudeCodeScope(r)
	cache := &scope.pi
	if !cache.mu.TryLock() {
		return nil, true
	}
	defer cache.mu.Unlock()
	if cache.scopeKey != v2CatalogScopeKey(r, "") || !time.Now().Before(cache.expires) {
		return nil, true
	}
	return cache.models, cache.partial
}

func (s Server) piCatalogRequest(r *http.Request, requestedID string) ([]piModel, bool) {
	scope := s.claudeCodeScope(r)
	cache := &scope.pi
	provider := r.PathValue("provider")
	var providerScope v2ProviderScope
	scoped := provider != ""
	if scoped {
		resolved, ok, err := s.v2ProviderForRequest(r)
		if err != nil || !ok {
			return nil, true
		}
		providerScope = resolved
	}
	requestedAPI, apiOK := v2CatalogAPI(r)
	if !apiOK {
		return nil, false
	}
	if scoped {
		if requestedAPI == "" {
			requestedAPI = v2ProviderDefaultAPI(providerScope)
		}
		if !slices.Contains(providerScope.Protocols, requestedAPI) {
			return []piModel{}, false
		}
	}
	cacheKey := v2CatalogScopeKey(r, requestedAPI)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	nameStore := s.v2Names
	if nameStore == nil {
		dir := ""
		if s.v2IDs != nil {
			dir = s.v2IDs.dir
		}
		nameStore = newV2ModelNames(dir)
	}
	if requestedID != "" {
		requestedID = nameStore.resolve(requestedID)
	}
	now := time.Now()
	cacheScopeMatches := cache.scopeKey == cacheKey
	previousModels := cache.models
	hadPrevious := cacheScopeMatches && !cache.expires.IsZero() && len(previousModels) > 0
	if cacheScopeMatches && piCacheCanServe(cache, now, requestedID) {
		return cache.models, cache.partial
	}
	if requestedID != "" {
		cache.unknownRefreshAt = now
	}
	ctx, cancel := context.WithTimeout(r.Context(), claudeCodeFetchDeadline)
	defer cancel()
	routes := s.claudeCodeRoutes(ctx)
	routes = append(routes, googleRoute(accounts.ProviderGemini))
	routes = append(routes, claudeCodeRoute{Name: "claude", API: claudeCodeAPIMessages, MessagesPath: "/v1/messages", ListPaths: []string{"/v1/models"}, AccountProvider: accounts.ProviderClaude})
	if scoped && providerScope.ID == "qwen" && requestedAPI == claudeCodeAPIChat {
		routes = []claudeCodeRoute{{Name: "qwen", API: claudeCodeAPIChat, MessagesPath: "/qwen/v1/chat/completions", ListPaths: []string{"/qwen/v1/models"}, AccountProvider: accounts.ProviderQwen}}
	}
	snapshot, generation, err := s.accountPolicySnapshotContext(ctx)
	if err != nil {
		cache.expires = time.Now().Add(3 * time.Second)
		cache.models, cache.partial = []piModel{}, true
		return cache.models, true
	}
	usageRows, _ := s.piUsageSnapshot()
	asOf := time.Now()
	type source struct {
		route    claudeCodeRoute
		account  accounts.Account
		binding  piBinding
		rows     []map[string]any
		ok       bool
		launched bool
	}
	var sources []*source
	var wg sync.WaitGroup
	for _, route := range routes {
		if scoped {
			selected, ok := v2ProviderRoute(providerScope, route, requestedAPI)
			if !ok {
				continue
			}
			route = selected
		} else if route.API == claudeCodeAPIMessages && slices.Contains(v2ProviderAPIs(route.AccountProvider), claudeCodeAPIChat) {
			route.API = claudeCodeAPIChat
			messagePath, listPath := v2ProviderChatPath("", route)
			route.MessagesPath = messagePath
			route.ListPaths = []string{listPath}
		}
		if _, _, ok := piOperationPaths(route.API); !ok || len(route.ListPaths) == 0 && route.Name != googleRouteName {
			continue
		}
		for index, entry := range snapshot {
			a := entry.Account
			providerMatches := accountProviderFor(accountProviderOrCodex(a)) == accountProviderFor(route.AccountProvider)
			if scoped && providerScope.ID == "qwen" && requestedAPI == claudeCodeAPIChat {
				providerMatches = accountProviderOrCodex(a).Family() == accounts.ProviderQwen
			}
			if !providerMatches || route.AuthMode != "" && route.AuthMode != a.AuthMode {
				continue
			}
			if s.piAccountState(entry, usageRows[piAccountIdentity(a)], asOf) != "serving" {
				continue
			}
			if scoped && !providerScope.allows(a) {
				continue
			}
			src := &source{route: route, account: a, binding: piBinding{provider: a.Provider, auth: a.AuthMode, credential: usageStatusCredentialKey(a)}}
			if index >= len(s.Accounts) {
				src.binding.owner = s.AccountRef
				src.binding.generation = generation
			}
			sources = append(sources, src)
			select {
			case scope.catalogSlots <- struct{}{}:
				src.launched = true
				wg.Go(func() {
					defer func() { <-scope.catalogSlots }()
					if src.route.Name == googleRouteName {
						src.rows, src.ok = s.googleAccountCatalog(ctx, src.account)
						return
					}
					allowed := piEligibility{piAccountIdentity(src.account): src.binding}
					probe := r.WithContext(context.WithValue(ctx, piEligibilityKey{}, allowed))
					src.rows, src.ok = s.piAccountCatalog(probe, src.route, src.account.ID)
				})
			case <-ctx.Done():
			}
		}
	}
	wg.Wait()
	type modelCandidate struct {
		src     *source
		row     map[string]any
		wireID  string
		baseID  string
		binding piBinding
	}
	var candidates []modelCandidate
	var nameInputs []v2ModelNameInput
	partial := false
	for _, src := range sources {
		if !src.launched || !src.ok {
			partial = true
			continue
		}
		publicID, err := s.v2IDs.id(src.account)
		if err != nil {
			partial = true
			continue
		}
		binding := src.binding
		binding.publicID = publicID
		publisher := piModelPublisher(src.route)
		positions := make(map[string]int)
		for _, row := range src.rows {
			name := cmp.Or(stringField(row, "id"), stringField(row, "slug"))
			visibility := stringField(row, "visibility")
			if name == "" || claudeCodeNotChat.MatchString(name) || visibility != "" && visibility != "list" {
				continue
			}
			id := v2CanonicalModelID(publisher, name)
			candidate := modelCandidate{src: src, row: row, wireID: name, baseID: id, binding: binding}
			if pos, ok := positions[id]; ok {
				if name == id {
					candidates[pos] = candidate
				}
				continue
			}
			positions[id] = len(candidates)
			candidates = append(candidates, candidate)
			nameInputs = append(nameInputs, v2ModelNameInput{publisher: publisher, wireID: id})
		}
	}
	namedModels, err := nameStore.assign(nameInputs)
	if err != nil {
		cache.models, cache.partial = []piModel{}, true
		cache.scopeKey = cacheKey
		cache.expires = time.Now().Add(3 * time.Second)
		return cache.models, true
	}
	models := []piModel{}
	index := map[string]int{}
	for i, candidate := range candidates {
		src := candidate.src
		name := namedModels[i]
		item := piMetadata(candidate.row, src.route, candidate.baseID)
		item.ID = name.id
		item.Aliases = slices.Compact(slices.Sorted(slices.Values(append(item.Aliases, name.aliases...))))
		if name.id != candidate.baseID {
			if slash := strings.IndexByte(name.id, '/'); slash >= 0 {
				item.Family = name.id[:slash] + "/" + item.Family
			}
		}
		if scoped {
			item.BasePath, item.Path, _ = v2ProviderOperationPaths(providerScope.ID, requestedAPI)
		}
		item.route = src.route
		item.wireModel = candidate.wireID
		if !scoped {
			item.route = piAutomaticRoute(item.route)
		}
		id := item.ID
		modelIndex, seen := index[id]
		if !seen {
			modelIndex = len(models)
			index[id] = modelIndex
			models = append(models, item)
		}
		m := &models[modelIndex]
		if m.API != item.API || m.allowed.has(piAccountIdentity(src.account)) {
			continue
		}
		if seen {
			if !piCanShareEligibility(m.route, item.route) {
				continue
			}
			m.merge(item)
			m.Aliases = slices.Compact(slices.Sorted(slices.Values(append(m.Aliases, item.Aliases...))))
		}
		candidate.binding.model = candidate.wireID
		m.allowed[piAccountIdentity(src.account)] = candidate.binding
		if s.ModelMetadata != nil {
			s.ModelMetadata.observe(piMetadataRoute(candidate.binding.provider, candidate.binding.auth))
		}
	}
	if !scoped {
		models = googleSourceModels(models, snapshot, s.GeminiPaidFallback)
	}
	slices.SortFunc(models, func(a, b piModel) int { return strings.Compare(a.ID, b.ID) })
	observedAt := time.Now()
	for i := range models {
		models[i].observedAt = observedAt
		models[i].Quota = []piQuota{}
	}
	cache.models, cache.partial = models, partial
	cache.scopeKey = cacheKey
	cache.expires = observedAt.Add(30 * time.Second)
	if partial {
		cache.expires = observedAt.Add(3 * time.Second)
	}
	if hadPrevious {
		before, _ := json.Marshal(previousModels)
		after, _ := json.Marshal(models)
		if !bytes.Equal(before, after) {
			s.notifyV2(r, "models.changed", "")
		}
	}
	return cache.models, cache.partial
}

func (scope v2ProviderScope) allows(a accounts.Account) bool {
	key := piAccountIdentity(a)
	for _, candidate := range scope.accounts {
		if piAccountIdentity(candidate) == key {
			return true
		}
	}
	return false
}
