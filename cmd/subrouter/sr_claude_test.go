package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/agents/claude"
	"oddparts.dev/subrouter/internal/proxy"
)

func TestSRClaudeWithoutLauncher(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("SUBROUTER_STATE_DIR", root)
	var out bytes.Buffer
	runner := srRunner{in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.claude(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "sr claude login [name]") {
		t.Fatalf("Claude management help missing: %q", out.String())
	}
	for _, arg := range []string{"proxy", "proxy-scope", "run", "env", "--resume"} {
		err := runner.claude(t.Context(), []string{arg})
		if err == nil || !strings.Contains(err.Error(), "unknown command") {
			t.Errorf("sr claude %s error = %v", arg, err)
		}
	}
}

func TestClaudeAddPublishesProfileToRunningAccountRef(t *testing.T) {
	root := t.TempDir()
	store := claude.Store{Dir: root}
	accountStore := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	ref, err := proxy.OpenAccountRef(accountStore, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	beforeGeneration := ref.Generation()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudePath := filepath.Join(binDir, "claude")
	script := `#!/bin/sh
if [ "$1" = "/login" ]; then
  printf '%s\n' '{"claudeAiOauth":{"accessToken":"claude-access","refreshToken":"claude-refresh","expiresAt":4102444800000}}' > "$CLAUDE_CONFIG_DIR/.credentials.json"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  printf '%s\n' '{"loggedIn":true,"email":"work@example.com","subscriptionType":"max"}'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(claudePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out bytes.Buffer
	runner := claudeRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(t.Context(), []string{"login", "work"}); err != nil {
		t.Fatal(err)
	}
	triggerClaudeAccountReload(t, ref)
	if ref.Generation() <= beforeGeneration {
		t.Fatalf("account generation = %d, want greater than %d", ref.Generation(), beforeGeneration)
	}
	if !containsClaudeAccount(ref.All(), "work") {
		t.Fatalf("running account snapshot did not load added Claude profile: %+v", ref.All())
	}
}

func TestClaudeLoginAcceptsEmailProfileName(t *testing.T) {
	root := t.TempDir()
	store := claude.Store{Dir: root}
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudePath := filepath.Join(binDir, "claude")
	script := `#!/bin/sh
if [ "$1" = "/login" ]; then
  printf '%s\n' '{"claudeAiOauth":{"accessToken":"claude-access","refreshToken":"claude-refresh","expiresAt":4102444800000}}' > "$CLAUDE_CONFIG_DIR/.credentials.json"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  printf '%s\n' '{"loggedIn":true,"email":"work@example.com","subscriptionType":"max"}'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(claudePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out bytes.Buffer
	runner := claudeRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(t.Context(), []string{"login", "work@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.FindProfile("work@example.com"); !ok {
		t.Fatalf("email-named Claude profile was not registered: %+v", store.ListProfiles())
	}
}

func TestClaudeLoginExistingProfileAdoptsVerifiedAuthorization(t *testing.T) {
	root := t.TempDir()
	store := claude.Store{Dir: root}
	if _, err := store.CreateProfile("work@example.com"); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudePath := filepath.Join(binDir, "claude")
	script := `#!/bin/sh
if [ "$1" = "/login" ]; then
  printf '%s\n' '{"claudeAiOauth":{"accessToken":"claude-access-2","refreshToken":"claude-refresh-2","expiresAt":4102444800000}}' > "$CLAUDE_CONFIG_DIR/.credentials.json"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  printf '%s\n' '{"loggedIn":true,"email":"work@example.com","subscriptionType":"max"}'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(claudePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out bytes.Buffer
	runner := claudeRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(t.Context(), []string{"login", "work@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.FindProfile("work@example.com"); !ok {
		t.Fatal("re-login removed the pre-existing Claude profile")
	}
}

func TestClaudeFailedLoginKeepsExistingProfile(t *testing.T) {
	root := t.TempDir()
	store := claude.Store{Dir: root}
	if _, err := store.CreateProfile("work"); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	runner := claudeRunner{store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	if err := runner.run(t.Context(), []string{"login", "work"}); err == nil {
		t.Fatal("failed Claude login unexpectedly succeeded")
	}
	if _, ok := store.FindProfile("work"); !ok {
		t.Fatal("failed re-login removed the pre-existing Claude profile")
	}
}

func TestClaudeRemovePublishesProfileToRunningAccountRef(t *testing.T) {
	root := t.TempDir()
	store := claude.Store{Dir: root}
	if _, err := store.UpsertCredentialProfile("work", claude.CredentialInfo{
		AccessToken: "claude-access", RefreshToken: "claude-refresh",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	accountStore := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	ref, err := proxy.OpenAccountRef(accountStore, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !containsClaudeAccount(ref.All(), "work") {
		t.Fatalf("initial account snapshot omitted Claude profile: %+v", ref.All())
	}
	beforeGeneration := ref.Generation()
	var out bytes.Buffer
	runner := claudeRunner{store: store, in: strings.NewReader(""), out: &out, errOut: &out}
	if err := runner.run(t.Context(), []string{"remove", "work"}); err != nil {
		t.Fatal(err)
	}
	triggerClaudeAccountReload(t, ref)
	if ref.Generation() <= beforeGeneration {
		t.Fatalf("account generation = %d, want greater than %d", ref.Generation(), beforeGeneration)
	}
	if containsClaudeAccount(ref.All(), "work") {
		t.Fatalf("running account snapshot retained removed Claude profile: %+v", ref.All())
	}
}

func TestClaudeFailedAddNeverPublishesIncompleteAccount(t *testing.T) {
	root := t.TempDir()
	store := claude.Store{Dir: root}
	accountStore := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	ref, err := proxy.OpenAccountRef(accountStore, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	beforeGeneration := ref.Generation()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	runner := claudeRunner{store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	if err := runner.run(t.Context(), []string{"login", "incomplete"}); err == nil {
		t.Fatal("failed Claude login unexpectedly succeeded")
	}
	if _, ok := store.FindProfile("incomplete"); ok {
		t.Fatal("failed Claude login retained its temporary profile")
	}
	triggerClaudeAccountReload(t, ref)
	if ref.Generation() != beforeGeneration {
		t.Fatalf("failed browser login published generation %d, want unchanged %d", ref.Generation(), beforeGeneration)
	}
	if containsClaudeAccount(ref.All(), "incomplete") {
		t.Fatalf("running account snapshot retained rolled-back Claude profile: %+v", ref.All())
	}
}

func TestClaudeNamedAddCancellationNeverPublishesVerifiedStage(t *testing.T) {
	runner, _, original := oauthLoginOwnershipRunner(t)
	ctx, cancel := context.WithCancel(t.Context())
	runner.afterAuthVerified = cancel
	if err := runner.addOAuth(ctx, "work@example.com"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled login = %v", err)
	}
	assertWorkingOAuthCredential(t, runner, original)
}

func TestClaudeNamedAddPublicationFailureNeverPublishesOrRetainsStage(t *testing.T) {
	root := t.TempDir()
	store := claude.Store{Dir: root}
	accountStore := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	ref, err := proxy.OpenAccountRef(accountStore, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	installSuccessfulClaudeLoginCLI(t, root, "work@example.com")
	wantErr := errors.New("publication unavailable")
	runner := claudeRunner{store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard,
		mutateProfileInventoryForTest: func(context.Context, func() (bool, error)) error { return wantErr },
	}
	if err := runner.addOAuth(t.Context(), "work"); !errors.Is(err, wantErr) {
		t.Fatalf("publication failure = %v", err)
	}
	if len(store.ListProfiles()) != 0 {
		t.Fatal("failed publication retained a target profile")
	}
	entries, err := os.ReadDir(store.InstancesDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			t.Fatalf("failed publication retained temporary authorization %s", entry.Name())
		}
	}
	if err := proxy.PublishAccountDiskMutation(t.Context(), root, func() (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	triggerClaudeAccountReload(t, ref)
	if containsClaudeAccount(ref.All(), "work") {
		t.Fatal("later publication exposed failed OAuth stage")
	}
}

func TestClaudeNamedAddPreservesCredentialAfterCompletionPublicationTeardownErrors(t *testing.T) {
	root := t.TempDir()
	store := claude.Store{Dir: root}
	accountStore := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	ref, err := proxy.OpenAccountRef(accountStore, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	installSuccessfulClaudeLoginCLI(t, root, "work@example.com")
	wantErr := errors.New("account transaction teardown failed")
	mutations := 0

	runner := claudeRunner{
		store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard,
		mutateProfileInventoryForTest: func(ctx context.Context, mutate func() (bool, error)) error {
			mutations++
			if err := proxy.PublishAccountDiskMutation(ctx, store.Dir, mutate); err != nil {
				return err
			}
			if mutations >= 1 {
				return wantErr
			}
			return nil
		},
	}
	err = runner.run(t.Context(), []string{"login", "work"})
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want post-commit completion teardown error", err)
	}
	profile, ok := store.FindProfile("work")
	if !ok {
		t.Fatal("post-commit completion teardown errors removed registered profile")
	}
	credential, readErr := store.ReadCredential(t.Context(), store.PreferredInstancePath(filepath.Join(store.InstancesDir(), profile.Dir)))
	if readErr != nil || credential == nil || credential.AccessToken != "claude-access" {
		t.Fatalf("registered credential = %+v, err = %v", credential, readErr)
	}
	triggerClaudeAccountReload(t, ref)
	if !containsClaudeAccount(ref.All(), "work") {
		t.Fatalf("published account snapshot omitted committed Claude profile: %+v", ref.All())
	}
}

func TestClaudeUnnamedAddCleansAuthenticatedTempAfterCanceledPublication(t *testing.T) {
	root := t.TempDir()
	store := claude.Store{Dir: root}
	installSuccessfulClaudeLoginCLI(t, root, "work@example.com")

	ctx, cancel := context.WithCancel(t.Context())
	runner := claudeRunner{
		store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard,
		afterAuthVerified: cancel,
	}
	if err := runner.run(ctx, []string{"login"}); err == nil {
		t.Fatal("unnamed add unexpectedly succeeded with canceled publication")
	}
	if profiles := store.ListProfiles(); len(profiles) != 0 {
		t.Fatalf("failed unnamed add registered profiles: %+v", profiles)
	}
	entries, err := os.ReadDir(store.InstancesDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			t.Fatalf("failed unnamed add retained authenticated temporary instance: %s", entry.Name())
		}
	}
}

func TestClaudeUnnamedAddPreservesRegisteredCredentialAfterPublicationTeardownError(t *testing.T) {
	root := t.TempDir()
	store := claude.Store{Dir: root}
	accountStore := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	ref, err := proxy.OpenAccountRef(accountStore, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	installSuccessfulClaudeLoginCLI(t, root, "work@example.com")
	wantErr := errors.New("account transaction teardown failed")

	runner := claudeRunner{
		store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard,
		mutateProfileInventoryForTest: func(ctx context.Context, mutate func() (bool, error)) error {
			if err := proxy.PublishAccountDiskMutation(ctx, store.Dir, mutate); err != nil {
				return err
			}
			return wantErr
		},
	}
	err = runner.run(t.Context(), []string{"login"})
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want post-commit teardown error", err)
	}
	profile, ok := store.FindProfile("work@example.com")
	if !ok {
		t.Fatal("post-commit teardown error removed registered profile")
	}
	credential, readErr := store.ReadCredential(t.Context(), store.PreferredInstancePath(filepath.Join(store.InstancesDir(), profile.Dir)))
	if readErr != nil || credential == nil || credential.AccessToken != "claude-access" {
		t.Fatalf("registered credential = %+v, err = %v", credential, readErr)
	}
	triggerClaudeAccountReload(t, ref)
	if !containsClaudeAccount(ref.All(), "work@example.com") {
		t.Fatalf("published account snapshot omitted committed Claude profile: %+v", ref.All())
	}
}

func TestClaudeNamedAddPreservesPublishedProfileAfterTeardownError(t *testing.T) {
	root := t.TempDir()
	store := claude.Store{Dir: root}
	accountStore := accounts.CodexStore{Dir: filepath.Join(root, "accounts")}
	ref, err := proxy.OpenAccountRef(accountStore, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	installSuccessfulClaudeLoginCLI(t, root, "work@example.com")
	wantErr := errors.New("account transaction teardown failed")

	runner := claudeRunner{
		store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard,
		mutateProfileInventoryForTest: func(ctx context.Context, mutate func() (bool, error)) error {
			if err := proxy.PublishAccountDiskMutation(ctx, store.Dir, mutate); err != nil {
				return err
			}
			return wantErr
		},
	}
	err = runner.run(t.Context(), []string{"login", "work"})
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want post-commit teardown error", err)
	}
	if _, ok := store.FindProfile("work"); !ok {
		t.Fatal("post-commit teardown error removed the verified published profile")
	}
	triggerClaudeAccountReload(t, ref)
	if !containsClaudeAccount(ref.All(), "work") {
		t.Fatalf("published account snapshot lost verified Claude profile: %+v", ref.All())
	}
}
func installSuccessfulClaudeLoginCLI(t *testing.T, root, email string) {
	t.Helper()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudePath := filepath.Join(binDir, "claude")
	script := `#!/bin/sh
if [ "$1" = "/login" ]; then
  printf '%s\n' '{"claudeAiOauth":{"accessToken":"claude-access","refreshToken":"claude-refresh","expiresAt":4102444800000}}' > "$CLAUDE_CONFIG_DIR/.credentials.json"
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  printf '%s\n' '{"loggedIn":true,"email":"` + email + `","subscriptionType":"max"}'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(claudePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func triggerClaudeAccountReload(t *testing.T, ref *proxy.AccountRef) {
	t.Helper()
	handler := proxy.Server{AccountRef: ref, MaxBodyBytes: 1 << 20}.Handler()
	request := httptest.NewRequest(http.MethodGet, "/_subrouter/accounts", nil)
	request.RemoteAddr = "127.0.0.1:12345"
	request.Host = "127.0.0.1:31415"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("account reload request status=%d body=%s", response.Code, response.Body.String())
	}
}

func containsClaudeAccount(all []accounts.Account, id string) bool {
	for _, account := range all {
		if account.Provider == accounts.ProviderClaude && account.ID == id {
			return true
		}
	}
	return false
}

func TestTenantProxyTransportRequiresHTTPSOffLoopback(t *testing.T) {
	// Keep this transport-policy test independent of whatever else is listening
	// on the conventional local Subrouter port. DNS and liveness selection for
	// loopback hostnames are covered by TestTenantScopedHTTPAllowsAndPinsSafeAddresses.
	localhostLookup := func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	for _, tc := range []struct {
		name      string
		baseURL   string
		tenantKey string
		wantErr   bool
	}{
		{name: "remote HTTPS", baseURL: "https://router.example/t/srt_team", tenantKey: "srt_team"},
		{name: "loopback IPv4 HTTP", baseURL: "http://127.0.0.1:31415/t/srt_team", tenantKey: "srt_team"},
		{name: "loopback localhost HTTP", baseURL: "http://localhost:31415/t/srt_team", tenantKey: "srt_team"},
		{name: "remote HTTP", baseURL: "http://router.example/t/srt_team", tenantKey: "srt_team", wantErr: true},
		{name: "remote HTTP without secret", baseURL: "http://router.example", tenantKey: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.name == "loopback localhost HTTP" {
				_, err = secureTenantServerURLWithResolvers(
					t.Context(), tc.baseURL,
					srServerConfig{TenantKey: tc.tenantKey}, localhostLookup, nil,
				)
			} else {
				_, err = secureTenantProxyURL(t.Context(), tc.baseURL, tc.tenantKey)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateTenantProxyTransport() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestPrepareClaudeLoginFastPathSeedsFreshDir(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, "profile")
	if err := prepareClaudeLoginFastPath(configDir); err != nil {
		t.Fatalf("prepareClaudeLoginFastPath: %v", err)
	}
	state, err := os.ReadFile(filepath.Join(configDir, ".claude.json"))
	if err != nil {
		t.Fatalf("read .claude.json: %v", err)
	}
	if !strings.Contains(string(state), `"hasCompletedOnboarding": true`) {
		t.Fatalf("onboarding not seeded:\n%s", state)
	}
	settings, err := os.ReadFile(filepath.Join(configDir, "settings.json"))
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	if !strings.Contains(string(settings), `"forceLoginMethod": "claudeai"`) {
		t.Fatalf("login method not seeded:\n%s", settings)
	}
}

func TestPrepareClaudeLoginFastPathPreservesExistingChoices(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(`{"theme":"light"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"forceLoginMethod":"console"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareClaudeLoginFastPath(dir); err != nil {
		t.Fatalf("prepareClaudeLoginFastPath: %v", err)
	}
	state, _ := os.ReadFile(filepath.Join(dir, ".claude.json"))
	if !strings.Contains(string(state), `"theme": "light"`) || !strings.Contains(string(state), `"hasCompletedOnboarding": true`) {
		t.Fatalf("existing state not preserved:\n%s", state)
	}
	settings, _ := os.ReadFile(filepath.Join(dir, "settings.json"))
	if !strings.Contains(string(settings), `"forceLoginMethod":"console"`) {
		t.Fatalf("existing login method overwritten:\n%s", settings)
	}
}
