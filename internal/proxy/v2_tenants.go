package proxy

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/tenant"
)

type v2TenantKey struct {
	ID           string              `json:"id"`
	Revision     string              `json:"revision"`
	CreatedAt    time.Time           `json:"created_at"`
	Capabilities []tenant.Capability `json:"capabilities"`
}

type v2TenantView struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	CreatedAt time.Time     `json:"created_at"`
	Keys      []v2TenantKey `json:"keys"`
}

func stackTenantError(w http.ResponseWriter, v2 bool, status int, message string) {
	if v2 {
		piError(w, "", status, piErrorType(status), message)
		return
	}
	http.Error(w, message, status)
}

func v2ViewTenant(t tenant.Tenant) v2TenantView {
	keys := make([]v2TenantKey, 0, len(t.Keys))
	for _, key := range t.Keys {
		capabilities := make([]tenant.Capability, 0, 2)
		for _, capability := range []tenant.Capability{tenant.CapabilityManageAccounts, tenant.CapabilityUse} {
			if key.Allows(capability) {
				capabilities = append(capabilities, capability)
			}
		}
		keys = append(keys, v2TenantKey{
			ID: key.Reference(t.ID), Revision: `"` + key.Revision(t.ID) + `"`,
			CreatedAt: key.CreatedAt.UTC(), Capabilities: capabilities,
		})
	}
	return v2TenantView{ID: t.ID, Name: t.Name, CreatedAt: t.CreatedAt.UTC(), Keys: keys}
}

func (m *MultiTenant) v2Tenants(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if m.Registry == nil {
		piError(w, "", http.StatusServiceUnavailable, "tenant_registry_unavailable", "Tenant registry unavailable")
		return
	}
	switch r.URL.Path {
	case v2Base + "/auth/stack":
		m.stackAuth(w, r, true)
		return
	case v2Base + "/auth/stack/tenant":
		m.stackTenantDelete(w, r, true)
		return
	}
	switch r.Method {
	case http.MethodGet:
		stored, err := m.Registry.List()
		if err != nil {
			v2TenantError(w, err)
			return
		}
		views := make([]v2TenantView, 0, len(stored))
		for _, t := range stored {
			if !t.Retired {
				views = append(views, v2ViewTenant(t))
			}
		}
		slices.SortFunc(views, func(a, b v2TenantView) int { return strings.Compare(a.ID, b.ID) })
		v2Page(w, r, views)
	case http.MethodPost:
		m.v2IssueTenantKey(w, r)
	case http.MethodDelete:
		m.v2RevokeTenantKey(w, r)
	}
}

func (m *MultiTenant) v2IssueTenantKey(w http.ResponseWriter, r *http.Request) {
	var created tenant.Tenant
	var key string
	var err error
	if id := r.PathValue("tenant"); id != "" {
		var input struct {
			Capabilities []tenant.Capability `json:"capabilities"`
		}
		if !v2DecodeTenantBody(w, r, &input, false) {
			return
		}
		created, key, err = m.Registry.CreateRestrictedKey(id, input.Capabilities)
	} else {
		var input struct {
			Name string `json:"name"`
		}
		if !v2DecodeTenantBody(w, r, &input, false) {
			return
		}
		if strings.TrimSpace(input.Name) == "" {
			piError(w, "", http.StatusBadRequest, "invalid_request_error", "Tenant name is required")
			return
		}
		created, key, err = m.Registry.Create(input.Name)
	}
	if err != nil {
		v2TenantError(w, err)
		return
	}
	writeJSON(w, map[string]any{"tenant": v2ViewTenant(created), "key": key})
}

func (m *MultiTenant) v2RevokeTenantKey(w http.ResponseWriter, r *http.Request) {
	revisions := r.Header.Values("If-Match")
	if len(revisions) == 0 || len(revisions) == 1 && strings.TrimSpace(revisions[0]) == "" {
		piError(w, "", http.StatusPreconditionRequired, "precondition_required", "If-Match is required")
		return
	}
	if len(revisions) != 1 {
		piError(w, "", http.StatusBadRequest, "invalid_request_error", "Provide one key revision in If-Match")
		return
	}
	revision := strings.TrimSpace(revisions[0])
	if len(revision) >= 2 && revision[0] == '"' && revision[len(revision)-1] == '"' {
		revision = revision[1 : len(revision)-1]
	}
	id := r.PathValue("tenant")
	if err := m.Registry.RevokeKeyAtRevision(id, r.PathValue("key"), revision, m.stackManagedKeyHashes(id)); err != nil {
		v2TenantError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (m *MultiTenant) stackManagedKeyHashes(id string) []string {
	project := m.StackProjectID
	if project == "" || len(m.StackTenantKeySecret) < 32 {
		return nil
	}
	manage, use := tenant.CapabilityManageAccounts, tenant.CapabilityUse
	namespaces := []string{
		project,
		stackTenantKeyNamespace(project, []tenant.Capability{manage}),
		stackTenantKeyNamespace(project, []tenant.Capability{use}),
		stackTenantKeyNamespace(project, []tenant.Capability{manage, use}),
	}
	hashes := make([]string, 0, len(namespaces))
	for _, namespace := range namespaces {
		if key, err := tenant.DeriveKey(m.StackTenantKeySecret, namespace, id); err == nil {
			hashes = append(hashes, tenant.HashKey(key))
		}
	}
	return hashes
}

func v2TenantError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, tenant.ErrTenantExists):
		piError(w, "", http.StatusConflict, "tenant_exists", "A tenant with that name already exists")
	case errors.Is(err, tenant.ErrTenantNotFound), errors.Is(err, tenant.ErrTenantRetired):
		piError(w, "", http.StatusNotFound, "tenant_not_found", "Tenant not found")
	case errors.Is(err, tenant.ErrKeyNotFound):
		piError(w, "", http.StatusNotFound, "tenant_key_not_found", "Tenant key not found")
	case errors.Is(err, tenant.ErrKeyCapabilitiesInvalid):
		piError(w, "", http.StatusBadRequest, "invalid_request_error", "Choose distinct tenant key capabilities")
	case errors.Is(err, tenant.ErrKeyRevisionConflict):
		piError(w, "", http.StatusConflict, "revision_conflict", "Tenant key revision changed")
	case errors.Is(err, tenant.ErrKeyManagedExternally):
		piError(w, "", http.StatusUnprocessableEntity, "unsupported_operation", "Stack manages this tenant key")
	default:
		piError(w, "", http.StatusInternalServerError, "tenant_registry_unavailable", "Tenant registry unavailable")
	}
}

func v2DecodeTenantBody(w http.ResponseWriter, r *http.Request, dst any, optional bool) bool {
	err := v2Decode(r, dst, tenantAdminMaxBodyBytes)
	if err == nil || optional && errors.Is(err, io.EOF) {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		piError(w, "", http.StatusRequestEntityTooLarge, "request_too_large", "Request too large")
	} else {
		piError(w, "", http.StatusBadRequest, "invalid_request_error", "Invalid JSON body")
	}
	return false
}

func v2Decode(r *http.Request, dst any, maxBytes int64) error {
	if r.Body == nil {
		return io.EOF
	}
	decoder := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	err := decoder.Decode(new(json.RawMessage))
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("expected one JSON value")
	}
	return err
}

func (m *MultiTenant) v2RegistryHandler() *http.ServeMux {
	mux := http.NewServeMux()
	var mutations *v2MutationStore
	var ids *v2Identities
	if m.Registry != nil {
		dir := filepath.Dir(m.Registry.Path())
		mutations = newV2MutationStore(dir)
		ids = newV2Identities(dir)
	}
	for pattern, op := range v2Patterns {
		if !op.global() {
			continue
		}
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != op.method {
				v2Unknown(w, r)
				return
			}
			w.Header().Set("X-Subrouter-Request-ID", rand.Text())
			if op.permission == "operator" && (!m.Base.v2Admin(r) || tenantKeyFromHeaders(r) != "") {
				piError(w, "", 403, "permission_error", "Server administrator required")
				return
			}
			if mutations == nil {
				piError(w, "", 503, "tenant_registry_unavailable", "Tenant registry unavailable")
				return
			}
			if op.idempotent() {
				r = m.Base.v2MutationCaller(r)
				if !mutations.admit(w, r) {
					return
				}
			}
			m.v2Tenants(w, r.WithContext(context.WithValue(r.Context(), v2CursorStore{}, ids)))
		})
	}
	return mux
}
