package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestLocalCredentialModeUsesDedicatedProxyAuthentication(t *testing.T) {
	config := routingConfig{
		CredentialSource: credentialSourceLocal,
		LocalProxyToken:  "dedicated-local-secret",
	}
	if got := routingServerProxyToken(config); got != "dedicated-local-secret" {
		t.Fatalf("server token = %q, want dedicated local secret", got)
	}
	if got := routingClientProxyToken(config, localBaseURL()); got != "dedicated-local-secret" {
		t.Fatalf("client token = %q, want dedicated local secret", got)
	}
}

func TestStorageLocalUsesLocalAccountsInsteadOfCloudOrLegacyRemote(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "cloud.json")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", path)
	saveLegacyRoutingFixture(t, path, `{"credentialSource":"team","localProxyToken":"fixture-team-token"}`)

	remoteRequests := atomic.Int32{}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		remoteRequests.Add(1)
		http.Error(w, "legacy remote must not be called", http.StatusInternalServerError)
	}))
	defer remote.Close()

	store := accounts.CodexStore{Dir: t.TempDir()}
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:   "local@example.com",
		AddedAt: time.Now().UTC().Format(time.RFC3339),
		Auth:    testCodexAuth("local@example.com", "acct_local"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := defaultSRServerStore(store).save(srServerFile{
		Default: "team",
		Servers: []srServerConfig{{Name: "team", URL: remote.URL}},
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	runner := srRunner{
		program: "sr",
		store:   store,
		out:     &out,
		errOut:  &out,
		client:  remote.Client(),
	}
	if err := runner.run(context.Background(), []string{"storage", "local"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runner.run(context.Background(), []string{"list"}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "local@example.com") {
		t.Fatalf("local storage did not list the local account:\n%s", got)
	}
	if strings.Contains(got, "Server: team") || remoteRequests.Load() != 0 {
		t.Fatalf("local storage contacted the legacy server (%d requests):\n%s", remoteRequests.Load(), got)
	}
}

func TestRecoveryCommandsSurviveMalformedRoutingConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	configPath := filepath.Join(t.TempDir(), "cloud.json")
	if err := os.WriteFile(filepath.Join(filepath.Dir(configPath), "routing.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBROUTER_CLOUD_CONFIG", configPath)
	local := healthServer(t, http.StatusOK)
	t.Setenv("SUBROUTER_LOCAL_BASE_URL", local.URL+"/v1")

	store := accounts.CodexStore{Dir: t.TempDir()}
	var out bytes.Buffer
	runner := srRunner{
		program: "sr",
		store:   store,
		in:      strings.NewReader(""),
		out:     &out,
		errOut:  &out,
		client:  local.Client(),
	}
	if err := runner.run(context.Background(), []string{"help"}); err != nil {
		t.Fatalf("help: %v", err)
	}
	if !strings.Contains(out.String(), "sr storage") {
		t.Fatalf("help output missing recovery command:\n%s", out.String())
	}
	out.Reset()
	if err := runner.run(context.Background(), []string{"doctor"}); err == nil {
		t.Fatal("doctor unexpectedly passed a malformed config")
	}
	if !strings.Contains(out.String(), "credential storage") {
		t.Fatalf("doctor did not diagnose the malformed config:\n%s", out.String())
	}
	if err := runner.run(t.Context(), []string{"storage", "local"}); err == nil {
		t.Fatal("storage local replaced unreadable routing settings")
	}
	if err := runner.run(t.Context(), []string{"server", "add", "named", "--url", "https://example.com"}); err != nil {
		t.Fatalf("register a named server with unreadable routing settings: %v", err)
	}
	if err := runner.run(t.Context(), []string{"server", "use", "named", "--no-codex-config"}); err == nil {
		t.Fatal("named server selection accepted unreadable routing settings")
	}
	servers, err := defaultSRServerStore(store).load()
	if err != nil {
		t.Fatal(err)
	}
	if servers.Default != "" {
		t.Fatal("failed server selection changed the default")
	}
	body, err := os.ReadFile(filepath.Join(filepath.Dir(configPath), "routing.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "{" {
		t.Fatal("unreadable routing settings were changed")
	}
}

func TestMissingRoutingConfigSelectsNamedServer(t *testing.T) {
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	config, err := loadRoutingConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.EffectiveCredentialSource() != credentialSourceNamedServer {
		t.Fatal("missing configuration must allow named server selection")
	}
}
