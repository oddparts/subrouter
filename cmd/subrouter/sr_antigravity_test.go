package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestSRAGYShowsManagementHelpAndRejectsLaunch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(home, "cloud.json"))
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", "http://127.0.0.1:1/v1")
	var out bytes.Buffer
	runner := srRunner{program: "sr", out: &out, errOut: &out}
	if err := runner.run(t.Context(), []string{"agy"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "sr agy add <label>") {
		t.Fatalf("AGY management help missing enrollment:\n%s", out.String())
	}
	if err := runner.run(t.Context(), []string{"agy", "proxy"}); err == nil || !strings.Contains(err.Error(), "use plain agy") {
		t.Fatalf("launch command error = %v", err)
	}
}

func TestSRAGYListsAccountsOnSelectedServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/_subrouter/accounts" || req.Method != http.MethodGet {
			t.Errorf("request = %s %s, want GET /_subrouter/accounts", req.Method, req.URL.Path)
			http.NotFound(w, req)
			return
		}
		_, _ = io.WriteString(w, `[{"id":"antigravity-subscription:google","label":"google","provider":"antigravity","auth_mode":"oauth"}]`)
	}))
	t.Cleanup(server.Close)
	t.Setenv("SUBROUTER_SERVER", "fixture")
	store := accounts.CodexStore{Dir: t.TempDir()}
	if err := defaultSRServerStore(store).save(srServerFile{
		Servers: []srServerConfig{{Name: "fixture", URL: server.URL}},
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	runner := srRunner{program: "sr", store: store, client: server.Client(), out: &out, errOut: &out}
	if err := runner.run(t.Context(), []string{"agy", "list"}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "google (antigravity-subscription:google)\n" {
		t.Fatalf("AGY account list = %q", got)
	}
}

func TestSRAGYEnrollmentRequiresExplicitCredentialFile(t *testing.T) {
	if _, err := antigravityEnrollmentGrant([]string{"add", "work"}); err == nil || !strings.Contains(err.Error(), "--credential-file") {
		t.Fatal("expected enrollment to require a credential file")
	}
	path := filepath.Join(t.TempDir(), "credential.json")
	if err := os.WriteFile(path, []byte(`{"refresh_token":"fixture","oauth_client_id":"client","oauth_client_secret":"fixture"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	grant, err := antigravityEnrollmentGrant([]string{"add", "work", "--credential-file", path})
	if err != nil {
		t.Fatal(err)
	}
	if grant.RefreshToken == "" || grant.OAuthClientID != "client" || grant.OAuthClientSecret == "" {
		t.Fatal("the credential file did not supply the grant and its client binding")
	}
}
