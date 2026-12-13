package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func assertV2MutationAdmission(t *testing.T, store *v2MutationStore, tenant, caller, path, key, body string, wantStatus int, wantCode string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if tenant != "" {
		r = r.WithContext(context.WithValue(r.Context(), claudeCodeTenantKey{}, tenant))
	}
	if caller != "" {
		r = withV2MutationCaller(r, caller)
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	if admitted := store.admit(w, r); admitted != (wantStatus == http.StatusOK) {
		t.Errorf("admitted = %t for expected status %d", admitted, wantStatus)
	}
	if w.Code != wantStatus {
		t.Errorf("status = %d, want %d", w.Code, wantStatus)
	}
	if wantCode == "" {
		got, err := io.ReadAll(r.Body)
		if err != nil || string(got) != body {
			t.Error("request body was changed")
		}
		return
	}
	var response struct{ Error struct{ Code string } }
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.Error.Code != wantCode {
		t.Errorf("error code = %q, want %q", response.Error.Code, wantCode)
	}
}

func TestV2MutationIdempotency(t *testing.T) {
	const imports = "/api/v2/admin/imports"
	dir := t.TempDir()
	store := newV2MutationStore(dir)
	assertV2MutationAdmission(t, store, "tenant1", "caller1", imports, "", "request", 400, "idempotency_key_required")
	oversize := httptest.NewRequest(http.MethodPost, imports, io.NopCloser(strings.NewReader(strings.Repeat("x", int(maxAccountImportBodyBytes)+1))))
	oversize.Header.Set("Idempotency-Key", "oversize")
	w := httptest.NewRecorder()
	if store.admit(w, oversize) || w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized stream returned %d, want 413", w.Code)
	}
	assertV2MutationAdmission(t, store, "", "", imports, "oversize", "request", 200, "")
	assertV2MutationAdmission(t, store, "tenant1", "caller1", imports, "same-key", "request", 200, "")

	restarted := newV2MutationStore(dir)
	assertV2MutationAdmission(t, restarted, "tenant1", "caller1", imports, "same-key", "request", 409, "operation_replayed")
	assertV2MutationAdmission(t, restarted, "tenant1", "caller1", imports, "same-key", "different", 409, "idempotency_conflict")
	assertV2MutationAdmission(t, restarted, "tenant1", "caller1", "/api/v2/admin/quota-resets", "same-key", "request", 200, "")
	assertV2MutationAdmission(t, restarted, "tenant1", "caller2", imports, "same-key", "request", 200, "")
	assertV2MutationAdmission(t, restarted, "tenant2", "caller1", imports, "same-key", "request", 200, "")

	restarted.now = func() time.Time { return time.Now().Add(v2MutationTTL + time.Minute) }
	assertV2MutationAdmission(t, restarted, "tenant1", "caller1", imports, "same-key", "request", 200, "")

	path := filepath.Join(store.dir, "operations.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, rawValue := range []string{"same-key", "tenant1", "caller1", "request"} {
		if strings.Contains(string(raw), rawValue) {
			t.Fatal("mutation store contains cleartext request details")
		}
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertV2MutationAdmission(t, restarted, "tenant1", "caller1", imports, "new-key", "request", 503, "idempotency_unavailable")
}

func TestV2MutationIdempotencyConcurrent(t *testing.T) {
	dir := t.TempDir()
	const requests = 12
	var wg sync.WaitGroup
	outcomes := make(chan int, requests)
	for range requests {
		wg.Go(func() {
			store := newV2MutationStore(dir)
			r := httptest.NewRequest(http.MethodPost, "/api/v2/admin/tenants", nil)
			r.Header.Set("Idempotency-Key", "create")
			w := httptest.NewRecorder()
			store.admit(w, r)
			outcomes <- w.Code
		})
	}
	wg.Wait()
	close(outcomes)
	admitted := 0
	for code := range outcomes {
		switch code {
		case http.StatusOK:
			admitted++
		case http.StatusConflict:
		default:
			t.Errorf("unexpected status %d", code)
		}
	}
	if admitted != 1 {
		t.Errorf("admitted %d requests, want 1", admitted)
	}
}
