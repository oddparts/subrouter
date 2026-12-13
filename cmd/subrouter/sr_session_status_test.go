package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/session"
)

func TestSRSessionsReadsSelectedServerAssignments(t *testing.T) {
	now := time.Now()
	entries := []serverSessionAssignment{
		{Assignment: session.Assignment{AgentType: "codex", SessionID: "new", AccountID: "account", UpdatedAt: now}, Active: true},
		{Assignment: session.Assignment{AgentType: "claude", SessionID: "old", AccountID: "account", UpdatedAt: now.Add(-48 * time.Hour)}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != "/_subrouter/sessions" || req.Header.Get("Authorization") != "Bearer fixture-admin" {
			t.Error("sessions did not use the authenticated server API")
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(entries)
	}))
	t.Cleanup(server.Close)
	t.Setenv("SUBROUTER_SERVER", "fixture")
	store := accounts.CodexStore{Dir: t.TempDir()}
	if err := defaultSRServerStore(store).save(srServerFile{
		Servers: []srServerConfig{{Name: "fixture", URL: server.URL, AdminToken: "fixture-admin"}},
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	runner := srRunner{store: store, client: server.Client(), out: &out, errOut: io.Discard}
	for _, test := range []struct {
		args []string
		want int
	}{
		{[]string{"sessions", "--json"}, 1},
		{[]string{"whoami", "--all", "--json"}, 2},
	} {
		out.Reset()
		if err := runner.run(t.Context(), test.args); err != nil {
			t.Fatal(err)
		}
		var got []serverSessionAssignment
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got) != test.want || got[0].SessionID != "new" {
			t.Fatalf("session list has %d entries, want %d with the active session first: %v", len(got), test.want, err)
		}
	}
}

func TestSRSessionsHonorsLocalSelectionAndExplicitOverride(t *testing.T) {
	var requests atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, `[]`)
	}))
	t.Cleanup(remote.Close)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(home, "routing.json"))
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:1/v1")
	t.Setenv("SUBROUTER_SERVER", "")
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	t.Setenv("SUBROUTER_STATE_DIR", "")
	if err := setRoutingSource(credentialSourceLocal, false); err != nil {
		t.Fatal(err)
	}
	store := accounts.CodexStore{Dir: t.TempDir()}
	if err := defaultSRServerStore(store).save(srServerFile{
		Default: "fixture",
		Servers: []srServerConfig{{Name: "fixture", URL: remote.URL}},
	}); err != nil {
		t.Fatal(err)
	}
	runner := srRunner{store: store, client: remote.Client(), out: io.Discard, errOut: io.Discard}
	if err := runner.run(t.Context(), []string{"sessions"}); err == nil || !strings.Contains(err.Error(), "local proxy is unavailable") {
		t.Fatalf("local sessions = %v, want local server unavailable", err)
	}
	if requests.Load() != 0 {
		t.Fatal("local sessions contacted the named server")
	}

	t.Setenv("SUBROUTER_SERVER", "fixture")
	if err := runner.run(t.Context(), []string{"sessions"}); err != nil {
		t.Fatalf("explicit named server: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatal("explicitly selected server was not queried once")
	}
}
