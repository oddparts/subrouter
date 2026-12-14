package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/proxy"
	"oddparts.dev/subrouter/internal/storepath"
)

func TestErrorsCommandReadsSelectedServer(t *testing.T) {
	home := errorsCommandHome(t)
	const adminToken = "fixture-admin"
	const importToken = "fixture-account-import"
	handler := (proxy.Server{
		AdminToken: adminToken, AccountImportToken: importToken,
		ErrorEvents: proxy.NewErrorEventLog("", nil),
	}).Handler()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != proxy.ErrorEventsPath {
			t.Error("expected GET to the upstream error report")
			http.NotFound(w, r)
			return
		}
		query := r.URL.Query()
		if query.Get("provider") != "claude" || query.Get("account") != "work" ||
			query.Get("since") != "2h" || query.Get("limit") != "5" {
			t.Error("unexpected error report filters")
		}
		r.RemoteAddr = "192.0.2.1:31415"
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()

	registry := srServerStore{Path: filepath.Join(storepath.LegacyCodexDir(), "servers.json")}
	tenantKey := "srt_" + strings.Repeat("a", 32)
	if err := registry.save(srServerFile{Default: "remote", Servers: []srServerConfig{
		{Name: "remote", URL: server.URL + "/v1", AdminToken: adminToken},
		{Name: "import-only", URL: server.URL, AccountImportToken: importToken},
		{Name: "tenant-key", URL: server.URL, TenantKey: tenantKey, AdminToken: adminToken},
		{Name: "tenant-url", URL: server.URL + "/t/" + tenantKey, AdminToken: adminToken},
	}}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, program, command, target, state, wantError string
		wantRequests                                     int32
	}{
		{name: "default", program: "sr", command: "errors", wantRequests: 1},
		{name: "named", program: "subrouter", command: "errors", target: "remote", wantRequests: 1},
		{name: "alias", program: "sr", command: "error", target: "remote", wantRequests: 1},
		{name: "import-only", program: "sr", command: "errors", target: "import-only", wantRequests: 1, wantError: "401 Unauthorized"},
		{name: "tenant-key", program: "sr", command: "errors", target: "tenant-key", wantError: "uses tenant routing"},
		{name: "tenant-url", program: "sr", command: "errors", target: "tenant-url", wantError: "uses tenant routing"},
		{name: "stopped-local", program: "sr", command: "errors", target: "local", wantError: "local proxy is unavailable"},
		{name: "missing", program: "sr", command: "errors", target: "missing", wantError: "server \"missing\" not found"},
		{name: "local-state", program: "sr", command: "errors", state: filepath.Join(home, "isolated"), wantError: "requires a Subrouter server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SUBROUTER_SERVER", tc.target)
			t.Setenv("SUBROUTER_STATE_DIR", tc.state)
			before := requests.Load()
			err := runForProgram(tc.program, []string{tc.command, "--provider", "claude", "--account", "work", "--since", "2h", "--limit", "5", "--json"})
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("error = %v, want %q", err, tc.wantError)
			}
			if got := requests.Load() - before; got != tc.wantRequests {
				t.Fatalf("requests = %d, want %d", got, tc.wantRequests)
			}
		})
	}
	for _, path := range []string{".subrouter", "isolated", "routing.json", "cloud.json"} {
		if _, err := os.Stat(filepath.Join(home, path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("error reports touched %s (stat error %v)", path, err)
		}
	}
}

func TestErrorsCommandDoesNotStartLocalDaemon(t *testing.T) {
	home := errorsCommandHome(t)
	t.Setenv("PATH", home)
	t.Setenv("SUBROUTER_SERVER", "local")
	err := runForProgram("sr", []string{"errors"})
	if err == nil || !strings.Contains(err.Error(), "local proxy is unavailable") {
		t.Fatalf("errors with the local daemon stopped = %v", err)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("error reports wrote %d entries in the home directory", len(entries))
	}
}

func TestErrorsCommandRejectsUnattestedLocalDaemon(t *testing.T) {
	home := errorsCommandHome(t)
	var reportRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == proxy.ErrorEventsPath {
			reportRequests.Add(1)
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()
	t.Setenv("SUBROUTER_SERVER", "local")
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", server.URL)
	err := runForProgram("sr", []string{"errors"})
	if err == nil || !strings.Contains(err.Error(), "local proxy account store does not match this CLI") {
		t.Fatalf("errors with an unattested local daemon = %v", err)
	}
	if got := reportRequests.Load(); got != 0 {
		t.Fatalf("requests to the unattested error report = %d", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".subrouter")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("errors wrote state while probing local authority: %v", err)
	}
}

func TestErrorsCommandRequiresSelectingTheLocalDaemon(t *testing.T) {
	home := errorsCommandHome(t)
	store := accounts.DefaultCodexStoreForReadOnlyInspection()
	initializeLocalDataTestStore(t, store)
	handler := (proxy.Server{
		AccountRef: proxy.NewAccountRef(store, nil, nil), LegacyStoreAttestation: true,
		ErrorEvents: proxy.NewErrorEventLog("", nil),
	}).Handler()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", server.URL)

	args := []string{"errors"}
	err := runForProgram("sr", args)
	if err == nil || !strings.Contains(err.Error(), "no Subrouter server selected") {
		t.Errorf("errors without a selected server = %v", err)
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("requests to the unselected local daemon = %d", got)
	}

	t.Setenv("SUBROUTER_SERVER", "local")
	t.Setenv("SUBROUTER_ACCOUNT_IMPORT_TOKEN", "unused-fixture")
	t.Setenv("SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE", filepath.Join(home, "nonexistent"))
	if err := runForProgram("sr", args); err != nil {
		t.Fatalf("errors with the local daemon selected = %v", err)
	}
}

func errorsCommandHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SUBROUTER_STATE_DIR", "")
	t.Setenv("SUBROUTER_SERVER", "")
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:0")
	t.Setenv("SUBROUTER_LOCAL_DATA_SOCKET", "")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(home, "cloud.json"))
	return home
}
