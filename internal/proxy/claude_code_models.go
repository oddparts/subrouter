package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/session"
)

// Claude Code's gateway discovery keeps only model ids matching /(claude|anthropic)/i, so every
// non-Claude model is offered as claude-sr.<route>.<id> and mapped back before it is forwarded.
const claudeCodeModelPrefix = "claude-sr."

const (
	claudeCodeAPIMessages  = "anthropic-messages"
	claudeCodeAPIChat      = "openai-completions"
	claudeCodeAPIResponses = "openai-responses"

	claudeCodeListDeadline  = 2 * time.Second
	claudeCodeFetchDeadline = 5 * time.Second
	// Model metadata may survive an idle workday while a bounded refresh runs.
	// Authority changes invalidate cached metadata immediately.
	claudeCodeMaxStale       = 24 * time.Hour
	claudeCodeCatalogMaxBody = 4 << 20
	claudeCodeSessionTTL     = 12 * time.Hour
	claudeCodeMaxSessions    = 4096
	claudeCodeMaxCached      = 128
	claudeCodeMaxPages       = 8
	claudeCodeMaxFacts       = 4096
	claudeCodeMaxFlights     = 32
)

// claudeCodeBackground tracks catalog work that outlives a request, so tests can wait for it.
var claudeCodeBackground sync.WaitGroup

func ccBackground(work func()) {
	claudeCodeBackground.Add(1)
	go func() {
		defer claudeCodeBackground.Done()
		work()
	}()
}

// claudeCodeListTTL is how long other routes' rows count as fresh; a variable so tests can make every list stale.
var claudeCodeListTTL = time.Minute

// Models that cannot hold a coding conversation: image, audio and video generators, embeddings, routers.
var claudeCodeNotChat = regexp.MustCompile(`(?i)(^|[-_.])(image|audio|tts|asr|video|embed|embedding|rerank|realtime)([-_.\d]|$)|^wan\d|^auto$|auto-review`)

// claudeCodeRoute is one way to reach a provider's models from Claude Code.
type claudeCodeRoute struct {
	Name            string
	API             string
	MessagesPath    string
	ListPaths       []string
	Codex           bool
	AuthMode        accounts.AuthMode
	AccountProvider accounts.Provider
}

// claudeCodeFacts is what a provider's catalog says about one model.
type claudeCodeFacts struct {
	Window          int
	Images          *bool
	Efforts         []string
	Thinking        bool    // the model refuses thinking off
	NoThinkingParam bool    // the endpoint rejects Qwen's enable_thinking switch
	Ratio           float64 // real input tokens per estimated token, learned from replies
}

type claudeCodeList struct {
	rows         []json.RawMessage
	byRoute      map[string][]json.RawMessage
	routeFetched map[string]time.Time
	expires      time.Time
	fetched      time.Time
}

type claudeCodePage struct {
	page    map[string]json.RawMessage
	expires time.Time
	fetched time.Time
}

type claudeCodeCatalogFlight struct {
	done    chan struct{}
	rows    []json.RawMessage
	page    map[string]json.RawMessage
	status  int
	failed  []byte
	recheck time.Time
}

type claudeCodeBackendKey struct{}
type claudeCodeTenantKey struct{}

func claudeCodeBackendRequest(r *http.Request, route claudeCodeRoute) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), claudeCodeBackendKey{}, route.AuthMode))
}

func claudeCodeBackendMode(ctx context.Context) accounts.AuthMode {
	mode, _ := ctx.Value(claudeCodeBackendKey{}).(accounts.AuthMode)
	return mode
}

type claudeCodeSession struct {
	model string
	seen  time.Time
}

// claudeCodeState is shared by every copy of a Server built from one Handler call.
type claudeCodeState struct {
	mu     sync.Mutex
	scoped bool
	// Session intent follows caller authority, not a provider token revision.
	sessionOwner     *claudeCodeState
	sessionAuthority [32]byte
	pi               piCatalogCache
	scopes           map[[32]byte]*claudeCodeState
	flights          map[[32]byte]*claudeCodeCatalogFlight
	catalogSlots     chan struct{}
	facts            map[string]claudeCodeFacts
	lists            map[[32]byte]claudeCodeList
	sessions         map[string]claudeCodeSession
	pages            map[[32]byte]claudeCodePage
	routesOf         map[string][]string // model id -> every alias serving it, in route order
}

func newClaudeCodeState() *claudeCodeState {
	return &claudeCodeState{
		scopes:       map[[32]byte]*claudeCodeState{},
		flights:      map[[32]byte]*claudeCodeCatalogFlight{},
		catalogSlots: make(chan struct{}, claudeCodeMaxFlights),
		facts:        map[string]claudeCodeFacts{},
		lists:        map[[32]byte]claudeCodeList{},
		sessions:     map[string]claudeCodeSession{},
		pages:        map[[32]byte]claudeCodePage{},
		routesOf:     map[string][]string{},
	}
}

// claudeCodeScope keeps entitlement and learned compatibility data inside the same
// authority as the catalog. Account policy changes invalidate that scope immediately.
func (s Server) claudeCodeScope(r *http.Request) *claudeCodeState {
	root := s.claudeCode
	if root.scoped {
		return root
	}
	h := sha256.New()
	tenantKey, _ := r.Context().Value(claudeCodeTenantKey{}).(string)
	fmt.Fprint(h, "tenant\x00", tenantKey, "\x00", session.ExtractUserEmail(r), "\x00")
	logical := s.claudeCodeLogical(r)
	presentedLease, _ := presentedSessionLeaseToken(r)
	for _, name := range []string{"Authorization", "X-Api-Key", "X-Subrouter-Lease", "X-Subrouter-Preferred-Account-ID"} {
		value := r.Header.Get(name)
		if logical != nil && logical.lease != nil {
			// Renewing a verified lease rotates its token, not its capability.
			if name == "X-Subrouter-Lease" ||
				name == "Authorization" && bearerToken(value) == presentedLease ||
				name == "X-Api-Key" && strings.TrimSpace(value) == presentedLease {
				value = ""
			}
		}
		fmt.Fprint(h, name, "\x00", value, "\x00")
	}
	if logical != nil && logical.lease != nil {
		lease := logical.lease
		fmt.Fprint(h, "lease\x00", lease.ID, "\x00", lease.ScopeKey, "\x00", lease.Provider, "\x00", lease.AuthMode, "\x00", lease.Model, "\x00")
	} else {
		fmt.Fprint(h, session.ExtractAccountID(r), "\x00")
	}
	var sessionAuthority [32]byte
	copy(sessionAuthority[:], h.Sum(nil))
	if provider := r.PathValue("provider"); provider != "" {
		api, _ := v2CatalogAPI(r)
		fmt.Fprint(h, "v2-provider\x00", provider, "\x00", api, "\x00")
	}
	snapshot, generation, err := s.accountPolicySnapshotContext(r.Context())
	fmt.Fprint(h, generation, "\x00", err != nil, "\x00")
	sort.Slice(snapshot, func(i, j int) bool {
		return string(snapshot[i].Account.Provider)+"/"+snapshot[i].Account.ID < string(snapshot[j].Account.Provider)+"/"+snapshot[j].Account.ID
	})
	for _, entry := range snapshot {
		account := entry.Account
		credential := sha256.Sum256([]byte(account.CredentialIdentity()))
		fmt.Fprintf(h, "%s/%s/%s/%x/%t/%d/%s/%s/%t\x00", account.Provider, account.ID, account.AuthMode, credential, entry.Policy.Enabled, entry.Policy.Priority, entry.Policy.EndsAt, entry.Policy.RenewsAt, entry.Policy.AvailableAt(time.Now()))
	}
	var key [32]byte
	copy(key[:], h.Sum(nil))
	root.mu.Lock()
	defer root.mu.Unlock()
	if scope := root.scopes[key]; scope != nil {
		return scope
	}
	if len(root.scopes) >= claudeCodeMaxCached {
		root.scopes = map[[32]byte]*claudeCodeState{}
	}
	scoped := newClaudeCodeState()
	scoped.scoped = true
	scoped.sessionOwner = root
	scoped.catalogSlots = root.catalogSlots
	scoped.sessionAuthority = sessionAuthority
	root.scopes[key] = scoped
	return scoped
}

func (c *claudeCodeState) factsFor(alias string) claudeCodeFacts {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.facts[alias]
}

func (c *claudeCodeState) known(alias string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.facts[alias]
	return ok
}

func (c *claudeCodeState) learn(alias string, edit func(*claudeCodeFacts)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, known := c.facts[alias]
	if !known && len(c.facts) >= claudeCodeMaxFacts {
		for model := range c.facts {
			delete(c.facts, model)
			break
		}
	}
	edit(&f)
	c.facts[alias] = f
}

// calibrate folds one reply's real input count into the model's estimate ratio.
func (c *claudeCodeState) calibrate(alias string, estimate, actual int) {
	if estimate <= 0 || actual <= 0 {
		return
	}
	ratio := min(2, max(0.2, float64(actual)/float64(estimate)))
	c.learn(alias, func(f *claudeCodeFacts) {
		if f.Ratio == 0 {
			f.Ratio = ratio
		} else {
			f.Ratio = 0.7*f.Ratio + 0.3*ratio
		}
	})
}

// failover lists the aliases to try for alias: itself first, then the other routes serving the same model.
func (c *claudeCodeState) failover(alias string) []string {
	_, id, _ := parseClaudeCodeModel(alias)
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []string{alias}
	for _, other := range c.routesOf[id] {
		if other != alias {
			out = append(out, other)
		}
	}
	return out
}

func (c *claudeCodeState) sessionState(sessionID string) (*claudeCodeState, string) {
	if c.sessionOwner != nil {
		return c.sessionOwner, string(c.sessionAuthority[:]) + "\x00" + sessionID
	}
	return c, sessionID
}

func (c *claudeCodeState) setMain(sessionID, model string) {
	c, sessionID = c.sessionState(sessionID)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if len(c.sessions) >= claudeCodeMaxSessions {
		for id, entry := range c.sessions {
			if now.Sub(entry.seen) > claudeCodeSessionTTL || len(c.sessions) >= claudeCodeMaxSessions {
				delete(c.sessions, id)
			}
		}
	}
	c.sessions[sessionID] = claudeCodeSession{model: model, seen: now}
}

func (c *claudeCodeState) mainModel(sessionID string) string {
	c, sessionID = c.sessionState(sessionID)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.sessions[sessionID]
	if !ok || time.Since(entry.seen) > claudeCodeSessionTTL {
		return ""
	}
	return entry.model
}

// parseClaudeCodeModel splits an alias into route and upstream id. A plain id is a Claude model.
func parseClaudeCodeModel(model string) (route, id, alias string) {
	bare := strings.TrimSuffix(strings.TrimSuffix(model, "[1m]"), "[1M]")
	rest, ok := strings.CutPrefix(bare, claudeCodeModelPrefix)
	if !ok {
		return "claude", model, bare
	}
	route, id, _ = strings.Cut(rest, ".")
	if decoded, err := url.PathUnescape(route); err == nil {
		route = decoded
	}
	return route, id, bare
}

func claudeCodeAlias(route, id string) string {
	// Provider names may contain dots, while model ids commonly contain them.
	// Escape the route delimiter so parsing cannot select a different backend.
	return claudeCodeModelPrefix + strings.ReplaceAll(route, ".", "%2E") + "." + id
}

// claudeCodeRoutes lists the non-Claude routes this tenant has accounts for, from the provider registry.
func (s Server) claudeCodeRoutes(ctx context.Context) []claudeCodeRoute {
	snapshot, _, err := s.accountPolicySnapshotContext(ctx)
	if err != nil {
		return nil
	}
	var all []accounts.Account
	for _, entry := range snapshot {
		if entry.Policy.AvailableAt(time.Now()) {
			all = append(all, entry.Account)
		}
	}
	enrolled := map[accounts.Provider]bool{}
	for _, account := range all {
		enrolled[account.Provider] = true
	}
	var routes []claudeCodeRoute
	if len(oauthAccounts(filterAccountsForProvider(all, accounts.ProviderCodex))) > 0 {
		routes = append(routes, claudeCodeRoute{Name: "codex", API: claudeCodeAPIResponses, MessagesPath: "/v1/responses", ListPaths: []string{"/v1/models?client_version=" + codexDefaultCatalogClientVersion}, Codex: true, AuthMode: accounts.AuthModeOAuth, AccountProvider: accounts.ProviderCodex})
	}
	for _, account := range filterAccountsForProvider(all, accounts.ProviderCodex) {
		if account.AuthMode == accounts.AuthModeAPIKey {
			routes = append(routes, claudeCodeRoute{Name: "openai", API: claudeCodeAPIResponses, MessagesPath: "/v1/responses", ListPaths: []string{"/v1/models"}, Codex: true, AuthMode: accounts.AuthModeAPIKey, AccountProvider: accounts.ProviderCodex})
			break
		}
	}
	type group struct {
		name, api, path string
		lists           []string
	}
	groups := map[accounts.Provider]*group{}
	var order []accounts.Provider
	for _, entry := range keyedProviders() {
		owner := entry.AccountProvider
		if owner == "" {
			owner = entry.Provider
		}
		// Only accounts stored under this exact provider count; a pooled family path would list another backend's models.
		if !enrolled[owner] {
			continue
		}
		g, ok := groups[owner]
		if !ok {
			g = &group{}
			groups[owner] = g
			order = append(order, owner)
		}
		if entry.Provider == owner {
			g.name = entry.PathPrefix
		}
		g.lists = append(g.lists, "/"+entry.PathPrefix+"/v1/models")
		// A provider reachable in the Messages format needs no translation, so that path wins.
		if g.api != claudeCodeAPIMessages && (entry.LeaseAPI == claudeCodeAPIMessages || entry.LeaseAPI == claudeCodeAPIChat) {
			g.api = entry.LeaseAPI
			g.path = "/" + entry.PathPrefix + "/v1/messages"
			if entry.LeaseAPI == claudeCodeAPIChat {
				g.path = "/" + entry.PathPrefix + "/v1/chat/completions"
			}
		}
	}
	for _, owner := range order {
		g := groups[owner]
		if g.api == "" || g.name == "" {
			continue
		}
		routes = append(routes, claudeCodeRoute{Name: g.name, API: g.api, MessagesPath: g.path, ListPaths: g.lists, AccountProvider: owner})
	}
	return routes
}

func (s Server) claudeCodeRoute(ctx context.Context, name string) (claudeCodeRoute, bool) {
	for _, route := range s.claudeCodeRoutes(ctx) {
		if route.Name == name {
			return route, true
		}
	}
	return claudeCodeRoute{}, false
}

// serveClaudeCodeModels gives cold callers the same bounded flight as warm refreshes.
// All providers start together so a slow Claude page cannot hide a ready extra route.
func (s Server) serveClaudeCodeModels(w http.ResponseWriter, r *http.Request, routes []claudeCodeRoute) {
	key := sha256.Sum256([]byte(r.Header.Get("Authorization") + "\x00" + r.Header.Get("X-Api-Key") + "\x00" + r.Header.Get("X-Subrouter-Lease")))
	ctx, cancel := context.WithTimeout(r.Context(), claudeCodeListDeadline)
	defer cancel()
	request := r.Clone(ctx)
	type pageResult struct {
		page   map[string]json.RawMessage
		status int
		failed []byte
	}
	pages := make(chan pageResult, 1)
	extra := make(chan []json.RawMessage, 1)
	go func() {
		if logical := s.claudeCodeLogical(r); logical != nil && logical.lease != nil {
			pages <- pageResult{}
			return
		}
		page, status, failed := s.claudeCodeClaudePage(request, key)
		pages <- pageResult{page, status, failed}
	}()
	go func() { extra <- s.claudeCodeExtraRows(request, key, routes) }()
	page := <-pages
	rows := <-extra
	if r.Context().Err() != nil {
		return
	}
	if page.page == nil {
		if len(rows) == 0 {
			status := page.status
			if status < 400 {
				status = http.StatusServiceUnavailable
			}
			if len(page.failed) == 0 {
				writeCCError(w, status, "overloaded_error", "model discovery did not complete before its deadline")
				return
			}
			w.WriteHeader(status)
			_, _ = w.Write(page.failed)
			return
		}
		page.page = map[string]json.RawMessage{"has_more": json.RawMessage("false")}
	}
	var data []json.RawMessage
	_ = json.Unmarshal(page.page["data"], &data)
	shown, routesOf := ccCurateRoutes(rows)
	s.claudeCode.mu.Lock()
	s.claudeCode.routesOf = routesOf
	s.claudeCode.mu.Unlock()
	data = append(ccCurate(data, func(id string) string { return id }), shown...)
	merged := map[string]json.RawMessage{}
	for k, v := range page.page {
		merged[k] = v
	}
	merged["data"], _ = json.Marshal(data)
	body, _ := json.Marshal(merged)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// startClaudeCodeFlight owns detached work until completion or its fixed deadline.
// Retirement cannot start new refreshes, including on stale-cache reads.
func (s Server) startClaudeCodeFlight(r *http.Request, key [32]byte, work func(*http.Request, *claudeCodeCatalogFlight)) *claudeCodeCatalogFlight {
	s.claudeCode.mu.Lock()
	defer s.claudeCode.mu.Unlock()
	if flight := s.claudeCode.flights[key]; flight != nil {
		if flight.recheck.IsZero() || time.Now().Before(flight.recheck) {
			return flight
		}
		delete(s.claudeCode.flights, key)
	}
	if len(s.claudeCode.flights) >= claudeCodeMaxPages+claudeCodeMaxFlights {
		for id, flight := range s.claudeCode.flights {
			select {
			case <-flight.done:
				delete(s.claudeCode.flights, id)
			default:
			}
		}
		if len(s.claudeCode.flights) >= claudeCodeMaxPages+claudeCodeMaxFlights {
			return nil
		}
	}
	if r.Context().Err() != nil || s.Lifecycle.Draining() {
		return nil
	}
	end, admitted := s.Lifecycle.TryBeginProxyRequest()
	if !admitted {
		return nil
	}
	if s.Lifecycle.Draining() {
		end()
		return nil
	}
	select {
	case s.claudeCode.catalogSlots <- struct{}{}:
	default:
		end()
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), claudeCodeFetchDeadline)
	if s.Lifecycle != nil {
		go func() {
			select {
			case <-s.Lifecycle.RetirementDone():
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	flight := &claudeCodeCatalogFlight{done: make(chan struct{}), status: http.StatusServiceUnavailable}
	s.claudeCode.flights[key] = flight
	ccBackground(func() {
		defer end()
		defer cancel()
		defer func() { <-s.claudeCode.catalogSlots }()
		work(r.Clone(ctx), flight)
		s.claudeCode.mu.Lock()
		if flight.status < 400 {
			delete(s.claudeCode.flights, key)
		} else if flight.recheck.IsZero() {
			flight.recheck = time.Now().Add(2 * time.Second)
		}
		close(flight.done)
		s.claudeCode.mu.Unlock()
	})
	return flight
}

func (s Server) claudeCodeClaudePage(r *http.Request, key [32]byte) (map[string]json.RawMessage, int, []byte) {
	pageKey := sha256.Sum256(append(append([]byte("claude-page\x00"), key[:]...), r.URL.Query().Get("limit")...))
	s.claudeCode.mu.Lock()
	cached, ok := s.claudeCode.pages[pageKey]
	s.claudeCode.mu.Unlock()
	if ok && time.Now().Before(cached.expires) {
		return cached.page, http.StatusOK, nil
	}
	flight := s.startClaudeCodeFlight(r, pageKey, func(request *http.Request, flight *claudeCodeCatalogFlight) {
		header := request.Header.Clone()
		header.Set("X-Subrouter-Agent", "claude")
		resp := s.claudeCodeInner(request, http.MethodGet, request.URL.RequestURI(), header, nil)
		body, readOK := readClaudeCodeCatalog(resp)
		var page map[string]json.RawMessage
		valid := readOK && resp.status == http.StatusOK && json.Unmarshal(body, &page) == nil && page != nil
		var rows []json.RawMessage
		valid = valid && json.Unmarshal(page["data"], &rows) == nil && rows != nil
		s.claudeCode.mu.Lock()
		defer s.claudeCode.mu.Unlock()
		flight.status, flight.failed = resp.status, body
		if !valid {
			flight.recheck = time.Now().Add(2 * time.Second)
			if retry := parseRetryAfter(resp.header.Get("Retry-After"), time.Now()); retry.After(flight.recheck) {
				flight.recheck = retry
			}
		}
		if !valid && resp.status == http.StatusOK {
			flight.status = http.StatusBadGateway
			flight.failed = nil
		}
		if valid {
			flight.page = page
			if len(s.claudeCode.pages) >= claudeCodeMaxPages {
				s.claudeCode.pages = map[[32]byte]claudeCodePage{}
			}
			s.claudeCode.pages[pageKey] = claudeCodePage{page: page, expires: time.Now().Add(claudeCodeListTTL), fetched: time.Now()}
		} else if resp.status == http.StatusUnauthorized || resp.status == http.StatusForbidden || resp.status == http.StatusNotFound {
			delete(s.claudeCode.pages, pageKey)
		}
	})
	if ok && time.Since(cached.fetched) < claudeCodeMaxStale {
		return cached.page, http.StatusOK, nil
	}
	if flight == nil {
		return nil, http.StatusServiceUnavailable, nil
	}
	select {
	case <-flight.done:
	case <-r.Context().Done():
	}
	s.claudeCode.mu.Lock()
	defer s.claudeCode.mu.Unlock()
	return flight.page, flight.status, flight.failed
}

func (s Server) claudeCodeExtraRows(r *http.Request, key [32]byte, routes []claudeCodeRoute) []json.RawMessage {
	s.claudeCode.mu.Lock()
	cached, ok := s.claudeCode.lists[key]
	s.claudeCode.mu.Unlock()
	if ok && time.Now().Before(cached.expires) {
		return cached.rows
	}
	flight := s.startClaudeCodeFlight(r, key, func(request *http.Request, flight *claudeCodeCatalogFlight) {
		s.buildClaudeCodeExtraRows(request, key, routes, flight)
	})
	if ok && time.Since(cached.fetched) < claudeCodeMaxStale {
		return cached.rows
	}
	if flight == nil {
		return nil
	}
	select {
	case <-flight.done:
	case <-r.Context().Done():
	}
	s.claudeCode.mu.Lock()
	defer s.claudeCode.mu.Unlock()
	return append([]json.RawMessage(nil), flight.rows...)
}

func (s Server) buildClaudeCodeExtraRows(r *http.Request, key [32]byte, routes []claudeCodeRoute, flight *claudeCodeCatalogFlight) {
	var wg sync.WaitGroup
	byRoute := map[string][]json.RawMessage{}
	observed := false
	routeFetched := map[string]time.Time{}
	s.claudeCode.mu.Lock()
	previous := s.claudeCode.lists[key]
	s.claudeCode.mu.Unlock()
	for _, route := range routes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows, valid, authoritative := s.claudeCodeRouteCatalog(r, route)
			s.claudeCode.mu.Lock()
			defer s.claudeCode.mu.Unlock()
			if valid {
				observed = true
				routeFetched[route.Name] = time.Now()
			}
			if !valid && !authoritative && time.Since(previous.routeFetched[route.Name]) < claudeCodeMaxStale {
				rows = previous.byRoute[route.Name]
				routeFetched[route.Name] = previous.routeFetched[route.Name]
			}
			byRoute[route.Name] = rows
			flight.rows = nil
			for _, candidate := range routes {
				flight.rows = append(flight.rows, byRoute[candidate.Name]...)
			}
		}()
	}
	wg.Wait()
	s.claudeCode.mu.Lock()
	defer s.claudeCode.mu.Unlock()
	if len(s.claudeCode.lists) >= claudeCodeMaxCached {
		s.claudeCode.lists = map[[32]byte]claudeCodeList{}
	}
	if observed {
		flight.status = http.StatusOK
	}
	s.claudeCode.lists[key] = claudeCodeList{rows: flight.rows, byRoute: byRoute, routeFetched: routeFetched, expires: time.Now().Add(claudeCodeListTTL), fetched: time.Now()}
}

func (s Server) claudeCodeRouteModels(r *http.Request, route claudeCodeRoute) []json.RawMessage {
	ctx, cancel := context.WithTimeout(r.Context(), claudeCodeListDeadline)
	defer cancel()
	key := sha256.Sum256([]byte("route-models\x00" + route.Name))
	return s.claudeCodeExtraRows(r.Clone(ctx), key, []claudeCodeRoute{route})
}

func (s Server) claudeCodeRouteCatalog(r *http.Request, route claudeCodeRoute) ([]json.RawMessage, bool, bool) {
	if r.Context().Err() != nil || s.Lifecycle.Draining() {
		return nil, false, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), claudeCodeFetchDeadline)
	defer cancel()
	r = claudeCodeBackendRequest(r.Clone(ctx), route)
	leaseModel := ""
	if logical := s.claudeCodeLogical(r); logical != nil && logical.lease != nil {
		leaseModel = logical.lease.Model
	}
	bodies := make([][]byte, len(route.ListPaths))
	statuses := make([]int, len(route.ListPaths))
	var wg sync.WaitGroup
	for i, path := range route.ListPaths {
		wg.Add(1)
		go func() {
			defer wg.Done()
			header := claudeCodeInnerHeader(r, route)
			header.Set("Accept", "application/json")
			resp := s.claudeCodeInner(r, http.MethodGet, path, header, nil)
			statuses[i] = resp.status
			if body, ok := readClaudeCodeCatalog(resp); ok && resp.status == http.StatusOK {
				bodies[i] = body
			}
		}()
	}
	wg.Wait()
	valid := false
	for _, body := range bodies {
		if body == nil {
			continue
		}
		var list struct {
			Data   []map[string]any `json:"data"`
			Models []map[string]any `json:"models"`
		}
		if json.Unmarshal(body, &list) != nil || list.Data == nil && list.Models == nil {
			continue
		}
		valid = true
		rows := append(list.Data, list.Models...)
		var out []json.RawMessage
		for _, m := range rows {
			id := stringField(m, "id")
			if id == "" {
				id = stringField(m, "slug")
			}
			if id == "" || claudeCodeNotChat.MatchString(id) || stringField(m, "visibility") == "hide" {
				continue
			}
			if leaseModel != "" && session.NormalizeModel(id) != leaseModel {
				continue
			}
			alias := claudeCodeAlias(route.Name, id)
			facts := claudeCodeCatalogFacts(m)
			s.claudeCode.learn(alias, func(f *claudeCodeFacts) {
				// Only what the catalog states; a refresh must not erase what replies taught.
				if facts.Window > 0 {
					f.Window = facts.Window
				}
				if facts.Images != nil {
					f.Images = facts.Images
				}
				if len(facts.Efforts) > 0 {
					f.Efforts = facts.Efforts
				}
			})
			name := stringField(m, "display_name")
			if name == "" {
				name = id
			}
			description := "subrouter " + route.Name
			if facts.Window > 0 {
				description += fmt.Sprintf(" · %dk", (facts.Window+500)/1000)
			}
			created := stringField(m, "created_at")
			if created == "" {
				created = "2026-01-01T00:00:00Z"
			}
			row, _ := json.Marshal(map[string]any{"type": "model", "id": alias, "display_name": name + " · " + route.Name, "description": description, "created_at": created})
			out = append(out, row)
		}
		if len(out) > 0 {
			return out, true, false
		}
	}
	if valid {
		return []json.RawMessage{}, true, false
	}
	authoritative := false
	for _, status := range statuses {
		authoritative = authoritative || status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound
	}
	return nil, false, authoritative
}

// Model discovery is metadata, so an oversized or truncated body is a failed observation.
func readClaudeCodeCatalog(resp *ccInnerResponse) ([]byte, bool) {
	defer resp.close()
	raw, err := io.ReadAll(io.LimitReader(resp.body, claudeCodeCatalogMaxBody+1))
	return raw, err == nil && len(raw) <= claudeCodeCatalogMaxBody
}

func claudeCodeCatalogFacts(m map[string]any) claudeCodeFacts {
	var f claudeCodeFacts
	for _, key := range []string{"context_window", "context_length", "context_window_tokens", "max_input_tokens"} {
		if n, ok := m[key].(float64); ok && n > 0 {
			f.Window = int(n)
			break
		}
	}
	if v, ok := m["supports_image_in"].(bool); ok {
		f.Images = &v
	} else {
		for _, key := range []string{"input_modalities", "modalities"} {
			if list, ok := m[key].([]any); ok {
				images := false
				for _, item := range list {
					images = images || item == "image"
				}
				f.Images = &images
				break
			}
		}
	}
	if levels, ok := m["supported_reasoning_levels"].([]any); ok {
		for _, level := range levels {
			if entry, ok := level.(map[string]any); ok && stringField(entry, "effort") != "" {
				f.Efforts = append(f.Efforts, stringField(entry, "effort"))
			}
		}
	}
	return f
}

func ccSmallestClaudeModel(rows []json.RawMessage) string {
	pick := ""
	for _, row := range rows {
		var m struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(row, &m)
		if pick == "" || strings.Contains(m.ID, "haiku") && !strings.Contains(pick, "haiku") {
			pick = m.ID
		}
	}
	return pick
}

func (s Server) claudeCodeSearchModel(r *http.Request) string {
	ctx, cancel := context.WithTimeout(r.Context(), claudeCodeListDeadline)
	defer cancel()
	request := r.Clone(ctx)
	u := *request.URL
	u.Path, u.RawPath, u.RawQuery = "/v1/models", "", ""
	request.URL = &u
	key := sha256.Sum256([]byte(r.Header.Get("Authorization") + "\x00" + r.Header.Get("X-Api-Key") + "\x00" + r.Header.Get("X-Subrouter-Lease")))
	page, _, _ := s.claudeCodeClaudePage(request, key)
	if page == nil {
		return ""
	}
	var rows []json.RawMessage
	_ = json.Unmarshal(page["data"], &rows)
	return ccSmallestClaudeModel(rows)
}
