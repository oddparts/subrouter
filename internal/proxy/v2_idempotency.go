package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"oddparts.dev/subrouter/internal/fsutil"
)

const (
	v2MutationTTL       = 30 * 24 * time.Hour
	v2MutationLimit     = 4096
	v2MutationMaxBytes  = 1 << 20
	v2MutationMaxKeyLen = 256
)

type v2MutationCallerKey struct{}

type v2MutationRow struct {
	Digest  string    `json:"digest"`
	Expires time.Time `json:"expires"`
}

type v2MutationStore struct {
	dir string
	now func() time.Time

	mu     sync.Mutex
	memory map[string]v2MutationRow
}

func newV2MutationStore(dir string) *v2MutationStore {
	if dir != "" {
		dir = filepath.Join(dir, ".v2-mutations")
	}
	return &v2MutationStore{dir: dir, now: time.Now, memory: make(map[string]v2MutationRow)}
}

func withV2MutationCaller(r *http.Request, identity string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), v2MutationCallerKey{}, v2MutationHash([]byte(identity))))
}

func v2MutationHash(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func (s *v2MutationStore) admit(w http.ResponseWriter, r *http.Request) bool {
	values := r.Header.Values("Idempotency-Key")
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(values) > 1 || len(key) > v2MutationMaxKeyLen {
		piError(w, "", http.StatusBadRequest, "invalid_idempotency_key", "Provide one Idempotency-Key of at most 256 bytes")
		return false
	}
	if key == "" {
		piError(w, "", http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key is required")
		return false
	}
	if r.ContentLength > maxAccountImportBodyBytes {
		piError(w, "", http.StatusRequestEntityTooLarge, "request_too_large", "Request too large")
		return false
	}

	var body []byte
	if r.Body != nil && r.Body != http.NoBody {
		original := http.MaxBytesReader(w, r.Body, maxAccountImportBodyBytes)
		var err error
		body, err = io.ReadAll(original)
		_ = original.Close()
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				piError(w, "", http.StatusRequestEntityTooLarge, "request_too_large", "Request too large")
			} else {
				piError(w, "", http.StatusBadRequest, "invalid_request_error", "Could not read request body")
			}
			return false
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}

	caller, _ := r.Context().Value(v2MutationCallerKey{}).(string)
	tenant, _ := r.Context().Value(claudeCodeTenantKey{}).(string)
	keyHash := v2MutationHash([]byte(key))
	id := v2MutationHash([]byte(caller + ":" + tenant + ":" + keyHash + ":" + r.Method + ":" + r.URL.Path))
	status, err := s.reserve(r.Context(), id, v2MutationHash(body))
	switch {
	case err != nil:
		piError(w, "", http.StatusServiceUnavailable, "idempotency_unavailable", "Could not reserve the operation")
	case status == "operation_replayed":
		piError(w, "", http.StatusConflict, status, "This operation was already admitted. Reconcile its result before trying again.")
	case status == "idempotency_conflict":
		piError(w, "", http.StatusConflict, status, "This Idempotency-Key is bound to a different request body")
	default:
		return true
	}
	return false
}

func (s *v2MutationStore) reserve(ctx context.Context, id, digest string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if s.dir == "" {
		if err := lockMutexContext(ctx, &s.mu); err != nil {
			return "", err
		}
		defer s.mu.Unlock()
		return s.insert(s.memory, id, digest)
	}

	lock, err := lockAccountImportTransaction(ctx, s.dir)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	path := filepath.Join(s.dir, "operations.json")
	rows, err := readV2MutationRows(path)
	if err != nil {
		return "", err
	}
	status, err := s.insert(rows, id, digest)
	if err != nil || status != "" {
		return status, err
	}
	if err := writeV2MutationRows(path, rows); err != nil {
		return "", err
	}
	return "", fsutil.SyncDir(filepath.Dir(s.dir))
}

func (s *v2MutationStore) insert(rows map[string]v2MutationRow, id, digest string) (string, error) {
	now := s.now()
	if row, ok := rows[id]; ok && row.Expires.After(now) {
		if row.Digest == digest {
			return "operation_replayed", nil
		}
		return "idempotency_conflict", nil
	}
	for key, row := range rows {
		if !row.Expires.After(now) {
			delete(rows, key)
		}
	}
	if len(rows) >= v2MutationLimit {
		return "", errors.New("mutation store is full")
	}
	rows[id] = v2MutationRow{Digest: digest, Expires: now.Add(v2MutationTTL).UTC()}
	return "", nil
}

func readV2MutationRows(path string) (map[string]v2MutationRow, error) {
	rows := make(map[string]v2MutationRow)
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return rows, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, v2MutationMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > v2MutationMaxBytes || json.Unmarshal(data, &rows) != nil || rows == nil || len(rows) > v2MutationLimit {
		return nil, errors.New("invalid mutation store")
	}
	for id, row := range rows {
		if len(id) != 2*sha256.Size || len(row.Digest) != 2*sha256.Size || row.Expires.IsZero() {
			return nil, errors.New("invalid mutation store record")
		}
	}
	return rows, nil
}

func writeV2MutationRows(path string, rows map[string]v2MutationRow) error {
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	// Reuse the same temporary path under the lock after a crash.
	temp := path + ".tmp"
	file, err := os.OpenFile(temp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		return err
	}
	return fsutil.SyncDir(filepath.Dir(path))
}
