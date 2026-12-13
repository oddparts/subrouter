package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/tenant"
)

const srV2Tenants = "/admin/tenants"

func (r srRunner) tenantV2AdminClient(ctx context.Context, server srServerConfig) (*srV2Client, error) {
	base, err := tenantAdminBaseURL(ctx, server)
	if err != nil {
		return nil, err
	}
	return r.serverV2ClientAt(ctx, server, base, 15*time.Second, addServerAdminAuth)
}

func (r srRunner) listRemoteTenants(ctx context.Context, server srServerConfig) ([]tenantAdminView, error) {
	v2, err := r.tenantV2AdminClient(ctx, server)
	if err != nil {
		return nil, err
	}
	if v2 != nil && v2.supports(http.MethodGet, srV2Tenants) {
		return fetchV2Tenants(ctx, v2, server)
	}
	var views []tenantAdminView
	err = r.tenantAdminRequest(ctx, server, http.MethodGet, "/_subrouter/tenants", nil, &views)
	return views, err
}

func fetchV2Tenants(ctx context.Context, v2 *srV2Client, server srServerConfig) ([]tenantAdminView, error) {
	path := srV2Base + srV2Tenants
	seen := make(map[string]bool)
	var views []tenantAdminView
	for {
		var page struct {
			Data       []tenantAdminView `json:"data"`
			NextCursor string            `json:"next_cursor"`
		}
		if err := v2.do(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, redactServerRequestError(err, server)
		}
		views = append(views, page.Data...)
		if page.NextCursor == "" {
			return views, nil
		}
		if seen[page.NextCursor] {
			return nil, fmt.Errorf("server %s repeated a tenant page cursor", server.Name)
		}
		seen[page.NextCursor] = true
		path = srV2Base + srV2Tenants + "?" + url.Values{"cursor": {page.NextCursor}}.Encode()
	}
}

func findV2Tenant(views []tenantAdminView, ref string) (tenantAdminView, error) {
	var matches []tenantAdminView
	for _, view := range views {
		if view.ID == ref {
			return view, nil
		}
		if strings.EqualFold(view.Name, ref) {
			matches = append(matches, view)
		}
	}
	switch len(matches) {
	case 0:
		return tenantAdminView{}, fmt.Errorf("tenant %q not found", ref)
	case 1:
		return matches[0], nil
	default:
		return tenantAdminView{}, fmt.Errorf("more than one tenant is named %q, use its ID", ref)
	}
}

type srV2TenantKeyResult struct {
	Tenant tenantAdminView `json:"tenant"`
	Key    string          `json:"key"`
}

func (r srRunner) tenantCreateV2(ctx context.Context, server srServerConfig, name string) (bool, error) {
	v2, err := r.tenantV2AdminClient(ctx, server)
	if err != nil || v2 == nil || !v2.supports(http.MethodPost, srV2Tenants) {
		return false, err
	}
	var created srV2TenantKeyResult
	if err := v2.doWithHeaders(ctx, http.MethodPost, srV2Base+srV2Tenants, map[string]string{"name": name}, &created, srV2IdempotencyHeaders()); err != nil {
		return true, redactServerRequestError(err, server)
	}
	if created.Key == "" || created.Tenant.ID == "" {
		return true, fmt.Errorf("server %s did not return the created tenant and its key", server.Name)
	}
	r.printTenantKeyOnce(server.Name, created.Tenant.ID, created.Tenant.Name, created.Key)
	return true, nil
}

func (r srRunner) tenantKeyCreateV2(ctx context.Context, server srServerConfig, ref string) (bool, error) {
	v2, err := r.tenantV2AdminClient(ctx, server)
	if err != nil || v2 == nil || !v2.supports(http.MethodGet, srV2Tenants) || !v2.supports(http.MethodPost, srV2Tenants+"/{tenant}/keys") {
		return false, err
	}
	views, err := fetchV2Tenants(ctx, v2, server)
	if err != nil {
		return true, err
	}
	found, err := findV2Tenant(views, ref)
	if err != nil {
		return true, err
	}
	path := srV2Base + srV2Tenants + "/" + url.PathEscape(found.ID) + "/keys"
	body := map[string][]tenant.Capability{"capabilities": {tenant.CapabilityUse, tenant.CapabilityManageAccounts}}
	var created srV2TenantKeyResult
	if err := v2.doWithHeaders(ctx, http.MethodPost, path, body, &created, srV2IdempotencyHeaders()); err != nil {
		return true, redactServerRequestError(err, server)
	}
	if created.Key == "" || created.Tenant.ID != found.ID {
		return true, fmt.Errorf("server %s did not return a key for tenant %s", server.Name, found.ID)
	}
	fmt.Fprintf(r.out, "New key for tenant %s (id %s) on %s\n", found.Name, found.ID, server.Name)
	fmt.Fprintf(r.out, "Tenant key (shown once, store it now): %s\n", created.Key)
	return true, nil
}

func isV2TenantKeyID(ref string) bool {
	if len(ref) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(ref)
	return err == nil && len(decoded) == 32
}

func (r srRunner) tenantKeyRevokeV2(ctx context.Context, server srServerConfig, ref, keyID string) error {
	v2, err := r.tenantV2AdminClient(ctx, server)
	if err != nil {
		return err
	}
	if v2 == nil || !v2.supports(http.MethodGet, srV2Tenants) || !v2.supports(http.MethodDelete, srV2Tenants+"/{tenant}/keys/{key}") {
		return fmt.Errorf("server %s does not advertise revocation by key ID", server.Name)
	}
	views, err := fetchV2Tenants(ctx, v2, server)
	if err != nil {
		return err
	}
	found, err := findV2Tenant(views, ref)
	if err != nil {
		return err
	}
	for _, key := range found.Keys {
		if key.ID != keyID {
			continue
		}
		if key.Revision == "" {
			return fmt.Errorf("server %s returned no tenant key revision", server.Name)
		}
		path := srV2Base + srV2Tenants + "/" + url.PathEscape(found.ID) + "/keys/" + url.PathEscape(keyID)
		if err := v2.doWithHeaders(ctx, http.MethodDelete, path, nil, nil, http.Header{"If-Match": {key.Revision}}); err != nil {
			return redactServerRequestError(err, server)
		}
		fmt.Fprintf(r.out, "Revoked key %s on tenant %s (%s)\n", keyID, found.Name, server.Name)
		return nil
	}
	return fmt.Errorf("key ID %s not found on tenant %s", keyID, found.ID)
}
