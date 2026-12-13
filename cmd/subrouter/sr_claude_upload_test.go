package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/agents/claude"
)

func TestUploadServerClaudeProfileUsesProtectedHTTPOnly(t *testing.T) {
	var preflightRequests, importRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/_subrouter/health" {
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		if req.URL.Path != "/_subrouter/account-import" {
			t.Errorf("path = %q, want account import endpoint", req.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		if got := req.Header.Get("Authorization"); got != "Bearer import-secret" {
			t.Error("Authorization header did not match the expected protected import credential")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch req.Method {
		case http.MethodGet:
			preflightRequests.Add(1)
		case http.MethodPost:
			importRequests.Add(1)
			var payload struct {
				Provider string `json:"provider"`
				Claude   *struct {
					Name       string                `json:"name"`
					Credential claude.CredentialInfo `json:"credential"`
				} `json:"claude"`
			}
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				t.Error(err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			if payload.Provider != "claude" || payload.Claude == nil || payload.Claude.Name != "work@example.test" {
				t.Errorf("unexpected Claude import payload: provider=%q profile set=%t", payload.Provider, payload.Claude != nil)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			if payload.Claude.Credential.RefreshToken != "claude-refresh" {
				t.Error("server did not receive the fresh Claude refresh-token chain")
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
		default:
			t.Errorf("method = %s, want GET preflight or POST import", req.Method)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer server.Close()

	var out bytes.Buffer
	fake := &recordingSRCommandRunner{}
	runner := srRunner{out: &out, errOut: &out, cmd: fake, client: server.Client()}
	uploaded, err := runner.uploadStagedClaudeToServer(
		t.Context(),
		srServerConfig{Name: "gcp-team", URL: server.URL, AdminToken: "import-secret"},
		"work@example.test",
		claude.CredentialInfo{AccessToken: "claude-access", RefreshToken: "claude-refresh", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !uploaded {
		t.Fatal("successful response did not acknowledge ownership by the server")
	}
	if preflightRequests.Load() != 1 || importRequests.Load() != 1 {
		t.Fatalf("account import requests = preflight:%d post:%d, want 1 each", preflightRequests.Load(), importRequests.Load())
	}
	for _, forbidden := range []string{"ssh", "scp", "gcloud"} {
		if fake.hasCommandPrefix(forbidden) {
			t.Fatalf("Claude upload must never execute %s: %#v", forbidden, fake.commands)
		}
	}
}

func TestClaudePushTransfersOAuthOwnershipAfterServerAcknowledges(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("SUBROUTER_STATE_DIR", root)
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(root, "routing.json"))
	t.Setenv("SUBROUTER_SERVER", "")
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	store := claude.DefaultStore()
	profile := "work"
	grant := claude.CredentialInfo{AccessToken: "fixture-access", RefreshToken: "fixture-refresh", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	if err := store.ImportProfileCredential(profile, grant); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(store.ClaudeConfigDir(profile), "settings.json")
	settings := []byte(`{"theme":"dark"}`)
	if err := os.WriteFile(settingsPath, settings, 0o600); err != nil {
		t.Fatal(err)
	}
	var acknowledge, sharedStore atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == "/_subrouter/health" {
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		if req.URL.Path != serverAccountImportPath {
			t.Errorf("unexpected account import path %q", req.URL.Path)
			http.NotFound(w, req)
			return
		}
		if req.Method == http.MethodPost {
			if !acknowledge.Load() {
				http.Error(w, "fixture rejection", http.StatusBadRequest)
				return
			}
			if sharedStore.Load() {
				if err := store.ImportProfileCredential(profile, grant); err != nil {
					t.Errorf("mock shared-store import: %v", err)
					http.Error(w, "fixture import failed", http.StatusInternalServerError)
					return
				}
			}
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer server.Close()
	accountStore := accounts.CodexStore{Dir: filepath.Join(store.Dir, "accounts")}
	file := srServerFile{Default: "remote", Servers: []srServerConfig{{Name: "remote", URL: server.URL}}}
	if err := defaultSRServerStore(accountStore).save(file); err != nil {
		t.Fatal(err)
	}
	runner := srRunner{store: accountStore, out: io.Discard, errOut: io.Discard, client: server.Client()}
	if err := runner.claude(t.Context(), []string{"push", profile}); err == nil {
		t.Fatal("server rejection reported success")
	}
	local, err := store.ReadCredential(t.Context(), store.ClaudeConfigDir(profile))
	if err != nil || local == nil || local.RefreshToken != grant.RefreshToken {
		t.Fatalf("server rejection changed the local grant: %v", err)
	}
	acknowledge.Store(true)
	sharedStore.Store(true)
	if err := runner.claude(t.Context(), []string{"push", profile}); err == nil || !strings.Contains(err.Error(), "changed during upload") {
		t.Fatalf("shared-store upload error = %v", err)
	}
	if local, err := store.ReadCredential(t.Context(), store.ClaudeConfigDir(profile)); err != nil || local == nil {
		t.Fatalf("shared-store upload cleared the server's grant: %v", err)
	}
	sharedStore.Store(false)
	if err := runner.claude(t.Context(), []string{"push", profile}); err != nil {
		t.Fatal(err)
	}
	if saved, ok := store.FindProfile(profile); !ok || !saved.RemoteOAuth {
		t.Fatal("server acknowledgment did not transfer OAuth ownership")
	}
	if local, err := store.ReadCredential(t.Context(), store.ClaudeConfigDir(profile)); err != nil || local != nil {
		t.Fatalf("local OAuth grant remained after upload: %v", err)
	}
	if actual, err := os.ReadFile(settingsPath); err != nil || !bytes.Equal(actual, settings) {
		t.Fatalf("account upload changed Claude Code settings: %v", err)
	}
}
