package proxy

import (
	"context"
	"crypto/rand"
	_ "embed"
	"net/http"
	"net/url"
	"strings"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/tenant"
)

const v2Base = "/api/v2"

//go:embed v2.openapi.json
var v2Spec []byte

func v2Path(path string) bool { return path == v2Base || strings.HasPrefix(path, v2Base+"/") }

type v2Endpoint struct {
	http.Handler
	route v2Route
}

type v2Route struct {
	method, path, permission, api string
	handle                        func(Server, http.ResponseWriter, *http.Request)
}

var (
	v2Routes   []v2Route
	v2Patterns = map[string]v2Route{}
	v2Matcher  = http.NewServeMux()
)

func init() {
	v2Routes = []v2Route{
		{"GET", "/", "read", "", Server.v2Index},
		{"GET", "/openapi.json", "read", "", Server.v2Index},
		{"GET", "/health", "read", "", Server.v2Index},
		{"GET", "/whoami", "read", "", Server.v2Index},
		{"GET", "/capabilities", "read", "", Server.v2Index},

		{"GET", "/requests/{request_id}", "pool", "", Server.v2Receipt},

		{"GET", "/events", "pool", "", Server.v2EventsHandler},

		{"GET", "/providers", "read", "", Server.v2Providers},
		{"GET", "/providers/{provider}", "read", "", Server.v2Providers},

		{"GET", "/models", "pool", "", Server.v2Native},
		{"GET", "/models/{id}", "pool", "", Server.v2Native},
		{"POST", "/c/anthropic/v1/messages", "pool", claudeCodeAPIMessages, Server.v2Native},
		{"POST", "/c/anthropic/v1/messages/count_tokens", "pool", claudeCodeAPIMessages, Server.v2Native},
		{"GET", googleModelsPath, "pool", "", Server.v2Native},
		{"POST", googleModelsPath + "/{operation}", "pool", "", Server.v2Native},
		{"GET", "/c/openai/models", "pool", "", Server.v2Native},
		{"GET", "/c/openai/responses", "pool", claudeCodeAPIResponses, Server.v2Native},
		{"POST", "/c/openai/responses", "pool", claudeCodeAPIResponses, Server.v2Native},
		{"POST", "/c/openai/responses/compact", "pool", claudeCodeAPIResponses, Server.v2Native},
		{"POST", "/c/openai/chat/completions", "pool", claudeCodeAPIChat, Server.v2Native},
		{"GET", "/p/{provider}/models", "pool", "", Server.v2Native},
		{"GET", "/p/{provider}/models/{id}", "pool", "", Server.v2Native},
		{"POST", "/p/{provider}/v1/messages", "pool", claudeCodeAPIMessages, Server.v2Native},
		{"POST", "/p/{provider}/v1/messages/count_tokens", "pool", claudeCodeAPIMessages, Server.v2Native},
		{"POST", "/p/{provider}/responses", "pool", claudeCodeAPIResponses, Server.v2Native},
		{"POST", "/p/{provider}/responses/compact", "pool", claudeCodeAPIResponses, Server.v2Native},
		{"POST", "/p/{provider}/chat/completions", "pool", claudeCodeAPIChat, Server.v2Native},
		{"GET", "/usage", "read", "", Server.v2Native},

		{"POST", "/p/antigravity/native/v1internal:generateContent", "pool", "", Server.v2Compat},
		{"POST", "/p/antigravity/native/v1internal:streamGenerateContent", "pool", "", Server.v2Compat},
		{"GET", "/c/claude-code/v1/models", "pool", "", Server.v2Compat},
		{"POST", "/c/claude-code/v1/messages", "pool", "", Server.v2Compat},
		{"POST", "/c/claude-code/v1/messages/count_tokens", "pool", "", Server.v2Compat},

		{"GET", "/accounts", "read", "", Server.v2Accounts},
		{"GET", "/accounts/{id}", "read", "", Server.v2Accounts},
		{"GET", "/accounts/{id}/usage", "read", "", Server.v2Accounts},

		{"GET", "/usage/events", "operator", "", Server.v2AccountingFeed},
		{"GET", "/usage/tokens", "operator", "", Server.v2Reports},
		{"GET", "/usage/devices", "operator", "", Server.v2Reports},
		{"GET", "/sessions", "manage", "", Server.v2Reports},
		{"GET", "/sessions/{agent}/{session_id}", "read", "", Server.v2Reports},
		{"DELETE", "/admin/sessions/{agent}/{session_id}", "operator", "", Server.v2Reports},

		{"GET", "/admin/accounts/{id}/policy", "manage", "", Server.v2Policy},
		{"PATCH", "/admin/accounts/{id}/policy", "manage", "", Server.v2Policy},
		{"POST", "/admin/accounts/{id}/rename", "manage", "", Server.v2Policy},
		{"DELETE", "/admin/accounts/{id}", "manage", "", Server.v2Policy},
		{"POST", "/admin/accounts/refresh", "manage", "", Server.v2Policy},

		{"GET", "/admin/imports", "import", "", Server.v2Imports},
		{"POST", "/admin/imports", "import", "", Server.v2Imports},
		{"POST", "/admin/accounts/{id}/qwen-console", "import", "", Server.v2Imports},

		{"GET", "/admin/accounts/{id}/credit", "read", "", Server.v2Billing},
		{"PUT", "/admin/accounts/{id}/credit", "manage", "", Server.v2Billing},
		{"GET", "/admin/reset-credits", "operator", "", Server.v2Billing},
		{"POST", "/admin/quota-resets", "operator", "", Server.v2Billing},

		{"GET", "/admin/tenants", "operator", "", nil},
		{"POST", "/admin/tenants", "operator", "", nil},
		{"POST", "/admin/tenants/{tenant}/keys", "operator", "", nil},
		{"DELETE", "/admin/tenants/{tenant}/keys/{key}", "operator", "", nil},

		{"GET", "/diagnostics/errors", "operator", "", Server.v2Diagnostics},
		{"GET", "/diagnostics/account-state", "operator", "", Server.v2Diagnostics},
		{"GET", "/diagnostics/credential-failures", "operator", "", Server.v2Diagnostics},
		{"GET", "/diagnostics/capacity", "operator", "", Server.v2Diagnostics},
		{"GET", "/diagnostics/placements", "operator", "", Server.v2Diagnostics},
		{"GET", "/diagnostics/traffic", "operator", "", Server.v2Diagnostics},
		{"GET", "/diagnostics/streams", "operator", "", Server.v2Diagnostics},
		{"GET", "/diagnostics/metrics", "operator", "", Server.v2Diagnostics},
		{"GET", "/diagnostics/transcript-stats", "operator", "", Server.v2Diagnostics},
	}
	for _, op := range v2Routes {
		for _, pattern := range op.patterns() {
			v2Patterns[pattern] = op
			v2Matcher.Handle(pattern, v2Endpoint{http.NotFoundHandler(), op})
		}
	}
}

func (op v2Route) patterns() []string {
	prefix := op.method + " " + v2Base
	if op.path == "/" {
		return []string{prefix, prefix + "/{$}"}
	}
	path := strings.Replace(op.path, "/models/{id}", "/models/{id...}", 1)
	path = strings.Replace(path, "/{session_id}", "/{session_id...}", 1)
	return []string{prefix + path}
}

type v2TenantContext struct{}
type v2Access struct {
	id  string
	key tenant.Key
}

func v2Tenant(r *http.Request) bool {
	_, ok := r.Context().Value(v2TenantContext{}).(v2Access)
	return ok
}

// ServeMux redirects cleaned paths before calling a handler. A redirect from
// a tenant worker would lose the tenant prefix and could replay a write.
func guardV2(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v2Path(r.URL.Path) && (!v2Path(r.URL.EscapedPath()) || v2Lookup(r).path == "") {
			v2Unknown(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func v2Lookup(r *http.Request) v2Route {
	handler, _ := v2Matcher.Handler(r)
	endpoint, ok := handler.(v2Endpoint)
	if !ok || endpoint.route.method != r.Method {
		return v2Route{}
	}
	return endpoint.route
}

func v2Match(r *http.Request) v2Route {
	if r.Pattern == "" {
		return v2Lookup(r)
	}
	return v2Patterns[r.Pattern]
}

func (op v2Route) tenantAllowed(key tenant.Key) bool {
	switch op.permission {
	case "read":
		return key.Allows(tenant.CapabilityUse) || key.Allows(tenant.CapabilityManageAccounts)
	case "pool":
		return key.Allows(tenant.CapabilityUse)
	case "manage", "import":
		return key.Allows(tenant.CapabilityManageAccounts)
	default:
		return false
	}
}

func (s *Server) initV2() {
	dir := s.v2IDs.dir
	s.v2Names = newV2ModelNames(dir)
	s.v2Receipts = newV2ReceiptStore(dir)
	s.v2Mutations = newV2MutationStore(dir)
	s.v2Events = newV2EventHub()
	if s.AccountRef != nil {
		ref := s.AccountRef
		ref.usageStatusMu.Lock()
		defer ref.usageStatusMu.Unlock()
		if ref.v2Calibration == nil {
			ref.v2Calibration = newV2CalibrationStore(dir)
			ref.v2Calibration.setIdentities(s.v2IDs)
		}
		s.v2Calibration = ref.v2Calibration
	} else {
		s.v2Calibration = newV2CalibrationStore(dir)
		s.v2Calibration.setIdentities(s.v2IDs)
	}
}

func (s Server) v2Admin(r *http.Request) bool {
	if s.AdminToken == "" && !localDataConnectionAuthorized(r) && !s.trustedLoopbackAdminRequest(r) {
		return false
	}
	return s.authorizeAdmin(r)
}

func (s Server) v2Allowed(r *http.Request, op v2Route) bool {
	if access, ok := r.Context().Value(v2TenantContext{}).(v2Access); ok {
		return op.tenantAllowed(access.key)
	}
	if op.path == "/usage/events" && s.accountingExportPool(r) != "" {
		return true
	}
	if op.path == "/diagnostics/metrics" && matchesConfiguredBearerToken(r, s.MetricsToken, "") {
		return true
	}
	switch op.permission {
	case "pool":
		return s.localProxyAuthorized(r)
	case "read":
		if strings.HasPrefix(op.path, "/sessions/") || strings.HasPrefix(op.path, "/admin/") {
			return s.v2Admin(r)
		}
		return s.localProxyAuthorized(r) || s.v2Admin(r) || s.matchesConfiguredAccountImportToken(r) && op.discovery()
	case "manage", "operator":
		return s.v2Admin(r)
	case "import":
		if s.adminRequestRejection(r) != "" {
			return false
		}
		if s.matchesConfiguredAccountImportToken(r) || s.matchesConfiguredAdminToken(r) || localDataConnectionAuthorized(r) {
			return true
		}
		return false
	}
	return false
}

func (op v2Route) discovery() bool {
	switch op.path {
	case "/", "/capabilities", "/openapi.json", "/health", "/whoami":
		return true
	}
	return false
}

func (op v2Route) global() bool {
	return op.handle == nil && op.path != ""
}

func (op v2Route) idempotent() bool {
	return op.method == "POST" && (op.path == "/admin/imports" || op.path == "/admin/quota-resets" || strings.HasPrefix(op.path, "/admin/tenants"))
}

func (s Server) v2Account(r *http.Request, id string) (accounts.AccountWithPolicy, error) {
	if !v2IdentityIDValid(id) {
		return accounts.AccountWithPolicy{}, errAccountPolicyNotFound
	}
	items, _, err := s.accountPolicySnapshotContext(r.Context())
	if err != nil {
		return accounts.AccountWithPolicy{}, err
	}
	for _, a := range items {
		public, err := s.v2IDs.id(a.Account)
		if err != nil {
			return accounts.AccountWithPolicy{}, err
		}
		if public == id {
			return a, nil
		}
	}
	return accounts.AccountWithPolicy{}, errAccountPolicyNotFound
}

func (s Server) v2MutationCaller(r *http.Request) *http.Request {
	if v2Tenant(r) {
		return r
	}
	who := "local"
	switch {
	case localDataConnectionAuthorized(r), s.trustedLoopbackAdminRequest(r):
	case s.matchesConfiguredAdminToken(r):
		who = "admin"
	case s.matchesConfiguredAccountImportToken(r):
		who = "import"

	}
	return withV2MutationCaller(r, who)
}

func tenantRequestError(w http.ResponseWriter, r *http.Request, message string, status int) {
	path := r.URL.Path
	if _, rest, ok := splitTenantPath(path); ok {
		path = rest
	}
	if !v2Path(path) {
		http.Error(w, message, status)
		return
	}
	w.Header().Set("X-Subrouter-Request-ID", rand.Text())
	w.Header().Set("Cache-Control", "private, no-store")
	probe := &http.Request{Method: r.Method, URL: &url.URL{Path: path}}
	op := v2Match(probe)
	piError(w, op.api, status, piErrorType(status), message)
}

func (s Server) registerV2(mux *http.ServeMux) {
	for pattern, op := range v2Patterns {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { s.serveV2(w, r, op) })
	}
	mux.HandleFunc(v2Base, v2Unknown)
	mux.HandleFunc(v2Base+"/", v2Unknown)
}

func v2Unknown(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Subrouter-Request-ID", rand.Text())
	piError(w, "", 404, "not_found_error", "Unknown endpoint")
}

func (s Server) serveV2(w http.ResponseWriter, r *http.Request, op v2Route) {
	if r.Method != op.method || strings.HasSuffix(op.path, "/models/{id}") && r.PathValue("id") == "" ||
		strings.HasSuffix(op.path, "/{session_id}") && r.PathValue("session_id") == "" {
		v2Unknown(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Subrouter-Request-ID", rand.Text())
	if retiredLeaseCredential(r) {
		piError(w, op.api, http.StatusUnauthorized, "authentication_error", "Session lease credentials have been removed")
		return
	}
	if !s.v2Allowed(r, op) {
		status := 401
		if s.localProxyAuthorized(r) {
			status = 403
		}
		piError(w, op.api, status, piErrorType(status), "Not authorized for this operation")
		return
	}
	if op.global() {
		v2Unknown(w, r)
		return
	}
	if op.idempotent() {
		r = s.v2MutationCaller(r)
		if !s.v2Mutations.admit(w, r) {
			return
		}
	}
	r = r.WithContext(context.WithValue(r.Context(), v2CursorStore{}, s.v2IDs))
	w, r, endAccounting := s.beginAccountingHTTP(w, r, op.api)
	defer endAccounting()
	op.handle(s, w, r)
}
