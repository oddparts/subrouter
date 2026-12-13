package proxy

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/buildversion"
	"oddparts.dev/subrouter/internal/tenant"
)

type v2Route struct{ method, path, permission string }

var v2Routes = []v2Route{
	{"GET", "/", "read"},
	{"GET", "/openapi.json", "read"},
	{"GET", "/requests/{request_id}", "pool"},
	{"GET", "/events", "pool"},
	{"GET", "/health", "read"},
	{"GET", "/whoami", "read"},
	{"GET", "/capabilities", "read"},
	{"GET", "/providers", "read"},
	{"GET", "/models", "pool"},
	{"GET", "/models/{id}", "pool"},
	{"POST", "/c/anthropic/v1/messages", "pool"},
	{"POST", "/c/anthropic/v1/messages/count_tokens", "pool"},
	{"POST", "/c/openai/responses", "pool"},
	{"POST", "/c/openai/responses/compact", "pool"},
	{"POST", "/c/openai/chat/completions", "pool"},
	{"GET", "/providers/{provider}", "read"},
	{"GET", "/p/{provider}/models", "pool"},
	{"GET", "/p/{provider}/models/{id}", "pool"},
	{"POST", "/p/{provider}/v1/messages", "pool"},
	{"POST", "/p/{provider}/v1/messages/count_tokens", "pool"},
	{"POST", "/p/{provider}/responses", "pool"},
	{"POST", "/p/{provider}/responses/compact", "pool"},
	{"POST", "/p/{provider}/chat/completions", "pool"},
	{"POST", "/p/bedrock/native/model/{model}/invoke", "pool"},
	{"POST", "/p/bedrock/native/model/{model}/invoke-with-response-stream", "pool"},
	{"POST", "/p/antigravity/native/v1internal:generateContent", "pool"},
	{"POST", "/p/antigravity/native/v1internal:streamGenerateContent", "pool"},
	{"GET", "/accounts", "read"},
	{"GET", "/accounts/{id}", "read"},
	{"GET", "/usage", "read"},
	{"GET", "/accounts/{id}/usage", "read"},
	{"GET", "/usage/tokens", "operator"},
	{"GET", "/usage/costs", "operator"},
	{"GET", "/usage/devices", "operator"},
	{"GET", "/sessions", "manage"},
	{"GET", "/sessions/{agent}/{session_id}", "read"},
	{"GET", "/admin/accounts/{id}/policy", "manage"},
	{"PATCH", "/admin/accounts/{id}/policy", "manage"},
	{"POST", "/admin/accounts/{id}/rename", "manage"},
	{"DELETE", "/admin/accounts/{id}", "manage"},
	{"POST", "/admin/accounts/refresh", "manage"},
	{"GET", "/admin/imports", "import"},
	{"POST", "/admin/imports", "import"},
	{"POST", "/admin/accounts/{id}/qwen-console", "import"},
	{"POST", "/admin/accounts/{id}/claude-web-balance", "manage"},
	{"GET", "/admin/accounts/{id}/credit", "read"},
	{"PUT", "/admin/accounts/{id}/credit", "manage"},
	{"GET", "/admin/reset-credits", "operator"},
	{"POST", "/admin/quota-resets", "operator"},
	{"DELETE", "/admin/sessions/{agent}/{session_id}", "operator"},
	{"GET", "/admin/tenants", "operator"},
	{"POST", "/admin/tenants", "operator"},
	{"POST", "/admin/tenants/{tenant}/keys", "operator"},
	{"DELETE", "/admin/tenants/{tenant}/keys/{key}", "operator"},
	{"GET", "/diagnostics/errors", "operator"},
	{"GET", "/diagnostics/account-state", "operator"},
	{"GET", "/diagnostics/credential-failures", "operator"},
	{"GET", "/diagnostics/capacity", "operator"},
	{"GET", "/diagnostics/placements", "operator"},
	{"GET", "/diagnostics/traffic", "operator"},
	{"GET", "/diagnostics/streams", "operator"},
	{"GET", "/diagnostics/metrics", "operator"},
	{"GET", "/diagnostics/transcript-stats", "operator"},
	{"POST", "/auth/stack", "stack"},
	{"DELETE", "/auth/stack/tenant", "stack"},
	{"GET", "/c/claude-code/v1/models", "pool"},
	{"POST", "/c/claude-code/v1/messages", "pool"},
	{"POST", "/c/claude-code/v1/messages/count_tokens", "pool"},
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

func v2Match(r *http.Request) v2Route {
	path := strings.TrimPrefix(r.URL.Path, v2Base)
	if path == "" {
		path = "/"
	}
	for _, route := range v2Routes {
		if route.method != r.Method {
			continue
		}
		if !strings.Contains(route.path, "{") {
			if route.path == path {
				return route
			}
			continue
		}
		// Model and session identifiers may themselves contain slashes.
		rest := path
		pattern, _, _ := strings.Cut(route.path, "{")
		if !strings.HasPrefix(path, pattern) {
			continue
		}
		var params [2][2]string
		n := 0
		matched := true
		for segment := range strings.SplitSeq(route.path[1:], "/") {
			if !strings.HasPrefix(rest, "/") {
				matched = false
				break
			}
			part, _, _ := strings.Cut(rest[1:], "/")
			if strings.HasPrefix(segment, "{") {
				name := segment[1 : len(segment)-1]
				if name == "session_id" || name == "id" && strings.Contains(route.path, "/models/") {
					part = rest[1:]
				}
				if part == "" || part == "." || part == ".." {
					matched = false
					break
				}
				params[n] = [2]string{name, part}
				n++
			} else if part != segment {
				matched = false
				break
			}
			rest = rest[len(part)+1:]
		}
		if matched && rest == "" {
			for _, kv := range params[:n] {
				r.SetPathValue(kv[0], kv[1])
			}
			return route
		}
	}
	return v2Route{}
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
	if s.AdminToken == "" && s.TailnetAuth == nil && !localDataConnectionAuthorized(r) && !s.trustedLoopbackAdminRequest(r) {
		return false
	}
	return s.authorizeAdmin(r)
}

func (s Server) v2Allowed(r *http.Request, op v2Route) bool {
	if access, ok := r.Context().Value(v2TenantContext{}).(v2Access); ok {
		return op.tenantAllowed(access.key)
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
		_, ok := s.authorizeTailnet(r)
		return ok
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
	return strings.HasPrefix(op.path, "/admin/tenants") || op.permission == "stack"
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

func (s Server) v2Index(w http.ResponseWriter, r *http.Request, path string) {
	w.Header().Set("Link", `</api/v2/openapi.json>; rel="service-desc"; type="application/json"`)
	switch path {
	case "/openapi.json":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(v2Spec)
		return
	case "/health":
		ready := s.ReadyCheck == nil || s.ReadyCheck() == nil
		writeJSON(w, map[string]any{"ready": ready && !s.Lifecycle.Draining(), "version": buildversion.Version()})
		return
	}
	hasAGY := false
	for _, a := range s.accountListContext(r.Context()) {
		if a.Provider == accounts.ProviderAntigravity {
			hasAGY = true
			break
		}
	}
	ops := []string{}
	permissions := []string{}
	links := map[string]string{"capabilities": "capabilities", "openapi": "openapi.json"}
	for _, op := range v2Routes {
		if strings.HasPrefix(op.path, "/p/bedrock/") && (s.Bedrock == nil || !s.Bedrock.configured()) {
			continue
		}
		if strings.HasPrefix(op.path, "/p/antigravity/") && !hasAGY {
			continue
		}
		if !s.v2Allowed(r, op) {
			continue
		}
		if op.global() && r.Context().Value(v2GlobalKey{}) == nil {
			continue
		}
		ops = append(ops, op.method+" "+op.path)
		if !slices.Contains(permissions, op.permission) {
			permissions = append(permissions, op.permission)
		}
		switch op.path {
		case "/models", "/usage", "/events", "/providers":
			key := op.path[1:]
			links[key] = key
		}
	}
	slices.Sort(ops)
	if path == "/whoami" {
		scope := "default"
		if access, ok := r.Context().Value(v2TenantContext{}).(v2Access); ok {
			scope = access.id
		}
		writeJSON(w, map[string]any{"scope": scope, "permissions": permissions})
		return
	}
	interfaces := []any{}
	if slices.Contains(permissions, "pool") {
		interfaces = []any{
			map[string]any{"base_path": "/c/openai", "protocols": []string{claudeCodeAPIChat, claudeCodeAPIResponses}, "translates": false},
			map[string]any{"base_path": "/c/anthropic", "protocols": []string{claudeCodeAPIMessages}, "translates": false},
			map[string]any{"base_path": "/c/claude-code", "protocols": []string{claudeCodeAPIMessages}, "translates": true},
		}
	}
	caps := map[string]any{"operations": ops, "transports": []string{"http", "sse"}, "interfaces": interfaces, "receipt_proof_header": "X-Subrouter-Receipt-Proof"}
	if path == "/capabilities" {
		writeJSON(w, caps)
		return
	}
	writeJSON(w, map[string]any{"api_version": "v2", "server_version": buildversion.Version(), "capabilities": caps, "links": links})
}

type v2GlobalKey struct{}

func v2Range(r *http.Request) (time.Time, time.Time, error) {
	q := r.URL.Query()
	end := time.Now().UTC()
	var err error
	if q.Has("to") {
		end, err = time.Parse(time.RFC3339Nano, q.Get("to"))
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
	}
	start := end.Add(-time.Hour)
	if q.Has("from") {
		start, err = time.Parse(time.RFC3339Nano, q.Get("from"))
	}
	if err != nil || !start.Before(end) || end.Sub(start) > 30*24*time.Hour {
		return time.Time{}, time.Time{}, errors.New("invalid time range")
	}
	return start, end, nil
}

type v2CursorStore struct{}

var v2PageKey = []byte(rand.Text())

func v2Page[T any](w http.ResponseWriter, r *http.Request, rows []T, metadata ...map[string]any) {
	q := r.URL.Query()
	cursor := q.Get("cursor")
	q.Del("cursor")
	limit := 100
	if q.Has("limit") {
		limit, _ = strconv.Atoi(q.Get("limit"))
	}
	if limit < 1 || limit > 500 {
		piError(w, "", 400, "invalid_limit", "Expected a limit between 1 and 500")
		return
	}
	key := v2PageKey
	if ids, ok := r.Context().Value(v2CursorStore{}).(*v2Identities); ok {
		var err error
		key, err = ids.reportReferenceKey()
		if err != nil {
			piError(w, "", 503, "cursor_unavailable", "Cannot sign page cursor")
			return
		}
	}
	signed := func(offset int) []byte {
		h := hmac.New(sha256.New, key)
		io.WriteString(h, "cursor\x00")
		for _, part := range []string{r.URL.Path, q.Encode(), r.Header.Get("Authorization"), r.Header.Get("X-Subrouter-Admin-Token")} {
			io.WriteString(h, part)
			h.Write([]byte{0})
		}
		if access, ok := r.Context().Value(v2TenantContext{}).(v2Access); ok {
			io.WriteString(h, access.key.Hash)
		}
		prefix := binary.BigEndian.AppendUint64(nil, uint64(offset))
		h.Write(prefix)
		return h.Sum(prefix)
	}
	offset := 0
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err == nil && len(raw) == 40 {
			offset = int(binary.BigEndian.Uint64(raw))
		}
		if offset <= 0 || offset > len(rows) || !hmac.Equal(raw, signed(offset)) {
			piError(w, "", 400, "invalid_cursor", "Invalid cursor")
			return
		}
	}
	end := min(offset+limit, len(rows))
	var next *string
	if end < len(rows) {
		value := base64.RawURLEncoding.EncodeToString(signed(end))
		next = &value
	}
	if rows == nil {
		rows = []T{}
	}
	out := map[string]any{}
	for _, fields := range metadata {
		for k, value := range fields {
			out[k] = value
		}
	}
	out["data"] = rows[offset:end]
	out["next_cursor"] = next
	writeJSON(w, out)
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
	case s.TailnetAuth != nil:
		if identity, ok := s.authorizeTailnet(r); ok {
			who = "tailnet/" + identity.String()
		}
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
	piError(w, v2APIs[op.path], status, piErrorType(status), message)
}

func (s Server) registerV2(mux *http.ServeMux) {
	mux.HandleFunc(v2Base, s.serveV2)
	mux.HandleFunc(v2Base+"/", s.serveV2)
}
