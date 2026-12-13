package tenant

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	ErrTenantNotFound         = errors.New("not found")
	ErrKeyNotFound            = errors.New("tenant key not found")
	ErrKeyRevisionConflict    = errors.New("tenant key revision changed")
	ErrKeyCapabilitiesInvalid = errors.New("invalid tenant key capabilities")
	ErrKeyManagedExternally   = errors.New("tenant key is managed externally")
)

func (k Key) Reference(tenantID string) string {
	return keyDigest("tenant-key", tenantID, k.Hash)
}

func (k Key) Revision(tenantID string) string {
	parts := []string{"tenant-key-revision", tenantID, k.Hash, k.CreatedAt.UTC().Format(time.RFC3339Nano), strconv.FormatBool(k.Restricted)}
	for _, capability := range k.Capabilities {
		parts = append(parts, string(capability))
	}
	return keyDigest(parts...)
}

func keyDigest(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (r *Registry) CreateRestrictedKey(tenantID string, capabilities []Capability) (Tenant, string, error) {
	if len(capabilities) == 0 || len(capabilities) > 2 {
		return Tenant{}, "", ErrKeyCapabilitiesInvalid
	}
	canonical := slices.Clone(capabilities)
	slices.Sort(canonical)
	for i, capability := range canonical {
		if (capability != CapabilityUse && capability != CapabilityManageAccounts) ||
			(i > 0 && capability == canonical[i-1]) {
			return Tenant{}, "", ErrKeyCapabilitiesInvalid
		}
	}
	return r.createKey(tenantID, canonical)
}

func (r *Registry) RevokeKeyAtRevision(tenantID, ref, revision string, protectedHashes []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	lock, err := r.lockRegistry()
	if err != nil {
		return err
	}
	defer lock.Close()
	file, err := r.loadFresh()
	if err != nil {
		return err
	}
	for i := range file.Tenants {
		t := &file.Tenants[i]
		if t.ID != tenantID || t.Retired {
			continue
		}
		for j, key := range t.Keys {
			if key.Reference(tenantID) != ref {
				continue
			}
			if key.Revision(tenantID) != revision {
				return ErrKeyRevisionConflict
			}
			if slices.Contains(protectedHashes, key.Hash) {
				return ErrKeyManagedExternally
			}
			t.Keys = slices.Delete(t.Keys, j, j+1)
			return r.save(file)
		}
		return ErrKeyNotFound
	}
	return ErrTenantNotFound
}
