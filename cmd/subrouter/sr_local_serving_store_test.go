//go:build !windows

package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestLocalServingStoreBindingSelectsSeparateDaemonState(t *testing.T) {
	home := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(home, ".subrouter", "codex", "accounts")}
	stateDir := filepath.Join(home, "candidate-state")
	if err := os.MkdirAll(filepath.Join(stateDir, "codex", "accounts"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLocalServingStoreBinding(t, store, stateDir)

	got, err := localServingStore(store)
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(stateDir, "codex", "accounts"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Dir != want {
		t.Fatalf("serving store = %q, want %q", got.Dir, want)
	}
}

func TestLocalServingStoreExplicitStateWinsOverBinding(t *testing.T) {
	home := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(home, "explicit", "codex", "accounts")}
	stateDir := filepath.Join(home, "candidate-state")
	if err := os.MkdirAll(filepath.Join(stateDir, "codex", "accounts"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLocalServingStoreBinding(t, store, stateDir)
	t.Setenv("SUBROUTER_STATE_DIR", filepath.Join(home, "explicit"))
	if err := os.Remove(localServingStoreBindingPath(store)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "missing"), localServingStoreBindingPath(store)); err != nil {
		t.Fatal(err)
	}

	got, err := localServingStore(store)
	if err != nil {
		t.Fatal(err)
	}
	if got.Dir != store.Dir {
		t.Fatalf("explicit serving store = %q, want %q", got.Dir, store.Dir)
	}
}

func TestLegacyV1ServingBindingFailsClosedForCredentialChannel(t *testing.T) {
	home := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(home, ".subrouter", "codex", "accounts")}
	stateA := filepath.Join(home, "state-a")
	stateB := filepath.Join(home, "state-b")
	for _, state := range []string{stateA, stateB} {
		if err := os.MkdirAll(filepath.Join(state, "codex", "accounts"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeLocalServingStoreBinding(t, store, stateA)
	storeA, err := localServingStore(store)
	if err != nil {
		t.Fatal(err)
	}
	writeLocalServingStoreBinding(t, store, stateB)
	writeLocalServingStoreBinding(t, store, stateA)
	var active atomic.Value
	active.Store(storeA)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/_subrouter/health" {
			writeLocalStoreAuthorityHealth(t, w, request, active.Load().(accounts.CodexStore), "enabled")
			return
		}
		if request.URL.Path == "/protected" {
			w.Header().Set("Connection", "close")
			_, _ = io.WriteString(w, "ok")
			return
		}
		http.NotFound(w, request)
	}))
	defer server.Close()
	client, err := newLocalDataClientWithResolver(server.Client(), server.URL, func() (accounts.CodexStore, error) {
		return localServingStore(store)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, requestErr := client.Get(server.URL + "/protected"); requestErr == nil || !strings.Contains(requestErr.Error(), "published private local data socket") {
		t.Fatalf("legacy v1 request error = %v, want fail-closed socket requirement", requestErr)
	}
}

func TestLocalServingStoreRejectsUnsafeBinding(t *testing.T) {
	home := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(home, ".subrouter", "codex", "accounts")}
	if err := os.MkdirAll(store.StoreDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	path := localServingStoreBindingPath(store)
	if err := os.WriteFile(path, []byte(`{"schema":"subrouter.local-serving-store/v1","state_dir":"relative"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := localServingStore(store); err == nil || !strings.Contains(err.Error(), "private regular file") {
		t.Fatalf("unsafe binding error = %v", err)
	}
}

func TestLocalServingStoreRejectsSchemaSocketMismatch(t *testing.T) {
	home := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(home, ".subrouter", "codex", "accounts")}
	accountsDir := filepath.Join(home, "served", "codex", "accounts")
	if err := os.MkdirAll(accountsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(localServingStoreBindingPath(store)), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"v1 with socket", fmt.Sprintf(`{"schema":%q,"accounts_dir":%q,"local_data_socket":"/private/tmp/data.sock"}`, localServingStoreSchemaV1, accountsDir)},
		{"v2 without socket", fmt.Sprintf(`{"schema":%q,"accounts_dir":%q}`, localServingStoreSchema, accountsDir)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(localServingStoreBindingPath(store), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := localServingStore(store); err == nil || !strings.Contains(err.Error(), "schema/socket") {
				t.Fatalf("mismatch error = %v", err)
			}
		})
	}
}

func TestLocalServingStoreMissingBindingPreservesDefault(t *testing.T) {
	store := accounts.CodexStore{Dir: filepath.Join(t.TempDir(), ".subrouter", "codex", "accounts")}
	got, err := localServingStore(store)
	if err != nil {
		t.Fatal(err)
	}
	if got.Dir != store.Dir {
		t.Fatalf("serving store = %q, want default %q", got.Dir, store.Dir)
	}
}

func TestLocalServingStoreRejectsInvalidBindings(t *testing.T) {
	home := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(home, ".subrouter", "codex", "accounts")}
	if err := os.MkdirAll(store.StoreDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	path := localServingStoreBindingPath(store)
	validState := filepath.Join(home, "valid-state")
	if err := os.MkdirAll(filepath.Join(validState, "codex", "accounts"), 0o700); err != nil {
		t.Fatal(err)
	}
	validAccounts, err := filepath.EvalSymlinks(filepath.Join(validState, "codex", "accounts"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accounts.StoreAuthorityProof(validAccounts, strings.Repeat("00", 32)); err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"malformed":     []byte(`{"schema":`),
		"unknown field": []byte(fmt.Sprintf(`{"schema":%q,"accounts_dir":%q,"extra":true}`, localServingStoreSchema, validAccounts)),
		"trailing value": []byte(fmt.Sprintf(
			`{"schema":%q,"accounts_dir":%q} {}`, localServingStoreSchema, validAccounts,
		)),
		"relative": []byte(fmt.Sprintf(`{"schema":%q,"accounts_dir":"relative"}`, localServingStoreSchema)),
		"stale": []byte(fmt.Sprintf(
			`{"schema":%q,"accounts_dir":%q}`, localServingStoreSchema, filepath.Join(home, "missing", "codex", "accounts"),
		)),
		"oversized": bytes.Repeat([]byte{'x'}, 4097),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := localServingStore(store); err == nil {
				t.Fatal("invalid serving-store binding unexpectedly succeeded")
			}
		})
	}
}

func TestLocalServingStoreRejectsSymlinkBindingAndPublicAuthorityKey(t *testing.T) {
	home := t.TempDir()
	store := accounts.CodexStore{Dir: filepath.Join(home, ".subrouter", "codex", "accounts")}
	stateDir := filepath.Join(home, "state")
	if err := os.MkdirAll(filepath.Join(stateDir, "codex", "accounts"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLocalServingStoreBinding(t, store, stateDir)
	path := localServingStoreBindingPath(store)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	realBinding := filepath.Join(home, "real-binding.json")
	if err := os.WriteFile(realBinding, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realBinding, path); err != nil {
		t.Skipf("symlink test unavailable: %v", err)
	}
	if _, err := localServingStore(store); err == nil {
		t.Fatal("symlinked serving-store binding unexpectedly succeeded")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	accountsDir := filepath.Join(stateDir, "codex", "accounts")
	keyPath := filepath.Join(filepath.Dir(accountsDir), ".store-authority-key")
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := localServingStore(store); err == nil {
		t.Fatal("public serving-store authority key unexpectedly succeeded")
	}
}

func writeLocalServingStoreBinding(t *testing.T, store accounts.CodexStore, stateDir string) {
	t.Helper()
	if err := os.MkdirAll(store.StoreDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	accountsDir, err := filepath.EvalSymlinks(filepath.Join(stateDir, "codex", "accounts"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accounts.StoreAuthorityProof(accountsDir, strings.Repeat("00", 32)); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"schema":%q,"accounts_dir":%q}`+"\n", localServingStoreSchemaV1, accountsDir)
	if err := os.WriteFile(localServingStoreBindingPath(store), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
