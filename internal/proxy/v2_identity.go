package proxy

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/fsutil"
)

const (
	v2IdentityFile     = ".v2-identities.json"
	v2IdentityLock     = ".v2-identities.lock"
	v2IdentityVersion  = 1
	v2IdentityAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"
)

// v2Identities maps private account identity digests to stable public IDs.
// Its directory is the tenant account store, so each tenant has an isolated map.
type v2Identities struct {
	dir       string
	mu        sync.Mutex
	ids       map[string]string
	random    io.Reader
	reportKey []byte
}

type v2IdentityFileData struct {
	Version int               `json:"version"`
	IDs     map[string]string `json:"ids"`
}

func newV2Identities(dir string) *v2Identities {
	return &v2Identities{dir: strings.TrimSpace(dir), ids: make(map[string]string), random: rand.Reader}
}

func (s *v2Identities) id(a accounts.Account) (string, error) {
	if s == nil {
		return "", errors.New("v2 identity store is unavailable")
	}
	provider, identity, err := v2AccountIdentity(a)
	if err != nil {
		return "", err
	}
	key := v2IdentityKey(provider, identity)

	s.mu.Lock()
	defer s.mu.Unlock()
	if id := s.ids[key]; id != "" {
		return id, nil
	}
	if s.dir == "" {
		id, err := s.newID(s.ids)
		if err != nil {
			return "", err
		}
		s.ids[key] = id
		return id, nil
	}
	return s.persistentID(key)
}

// v2AccountIdentity prefers a provider-owned stable ID. Claude profiles lack
// one, so their configured source path preserves identity through profile renames.
func v2AccountIdentity(a accounts.Account) (accounts.Provider, string, error) {
	provider := accountProviderOrCodex(a)
	if provider == accounts.ProviderClaude && filepath.IsAbs(a.Source) {
		return provider, filepath.Clean(a.Source), nil
	}
	// Codex account_id is a workspace identifier and can be shared by several
	// logins. Its owner-keyed ID distinguishes those accounts across refreshes.
	if provider == accounts.ProviderCodex {
		if identity := strings.TrimSpace(a.ID); identity != "" {
			return provider, identity, nil
		}
		return "", "", errors.New("v2 account identity is required")
	}
	if identity := strings.TrimSpace(a.AccountID); identity != "" {
		return provider, identity, nil
	}
	if identity := strings.TrimSpace(a.ID); identity != "" {
		return provider, identity, nil
	}
	return "", "", errors.New("v2 account identity is required")
}

func v2IdentityKey(provider accounts.Provider, identity string) string {
	sum := sha256.Sum256([]byte(string(provider) + "\x00" + identity))
	return hex.EncodeToString(sum[:])
}

func (s *v2Identities) persistentID(key string) (string, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return "", fmt.Errorf("create v2 identity directory: %w", err)
	}
	lock, err := os.OpenFile(filepath.Join(s.dir, v2IdentityLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", fmt.Errorf("open v2 identity lock: %w", err)
	}
	defer lock.Close()
	if locked, err := lockAdmissionFile(lock, true, false); err != nil || !locked {
		return "", errors.New("could not lock v2 identities")
	}

	path := filepath.Join(s.dir, v2IdentityFile)
	data, err := readV2IdentityFile(path)
	if err != nil {
		return "", err
	}
	if id := data.IDs[key]; id != "" {
		s.ids = data.IDs
		return id, nil
	}
	id, err := s.newID(data.IDs)
	if err != nil {
		return "", err
	}
	data.IDs[key] = id
	body, err := json.Marshal(data)
	if err != nil {
		return "", fmt.Errorf("encode v2 identities: %w", err)
	}
	if err := fsutil.WriteFileAtomic(path, body, 0o600); err != nil {
		return "", fmt.Errorf("persist v2 identity: %w", err)
	}
	s.ids = data.IDs
	return id, nil
}

func readV2IdentityFile(path string) (v2IdentityFileData, error) {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return v2IdentityFileData{Version: v2IdentityVersion, IDs: make(map[string]string)}, nil
	}
	if err != nil {
		return v2IdentityFileData{}, fmt.Errorf("read v2 identities: %w", err)
	}
	var data v2IdentityFileData
	if err := json.Unmarshal(body, &data); err != nil {
		return v2IdentityFileData{}, fmt.Errorf("decode v2 identities: %w", err)
	}
	if data.Version != v2IdentityVersion || data.IDs == nil {
		return v2IdentityFileData{}, errors.New("unsupported or invalid v2 identity store")
	}
	used := make(map[string]struct{}, len(data.IDs))
	for key, id := range data.IDs {
		if len(key) != sha256.Size*2 || !v2IdentityIDValid(id) {
			return v2IdentityFileData{}, errors.New("invalid v2 identity entry")
		}
		if _, exists := used[id]; exists {
			return v2IdentityFileData{}, errors.New("duplicate v2 public identity")
		}
		used[id] = struct{}{}
	}
	return data, nil
}

func (s *v2Identities) newID(existing map[string]string) (string, error) {
	used := make(map[string]struct{}, len(existing))
	for _, id := range existing {
		used[id] = struct{}{}
	}
	random := s.random
	if random == nil {
		random = rand.Reader
	}
	var raw [5]byte
	for range 32 {
		if _, err := io.ReadFull(random, raw[:]); err != nil {
			return "", fmt.Errorf("generate v2 public identity: %w", err)
		}
		id := encodeV2Identity(raw)
		if _, exists := used[id]; !exists {
			return id, nil
		}
	}
	return "", errors.New("could not allocate unique v2 public identity")
}

func encodeV2Identity(raw [5]byte) string {
	return base32.NewEncoding(v2IdentityAlphabet).WithPadding(base32.NoPadding).EncodeToString(raw[:])
}

func v2IdentityIDValid(id string) bool {
	if len(id) != 8 {
		return false
	}
	for _, char := range id {
		if !strings.ContainsRune(v2IdentityAlphabet, char) {
			return false
		}
	}
	return true
}
