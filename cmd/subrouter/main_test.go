package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/proxy"
	"oddparts.dev/subrouter/selectacct"
)

func TestStandaloneUsageFetchOnlyRunsWhenAutoSwitchIsDisabled(t *testing.T) {
	tests := []struct {
		name       string
		fetchUsage bool
		interval   time.Duration
		want       bool
	}{
		{name: "interval zero", fetchUsage: true, want: true},
		{name: "negative interval", fetchUsage: true, interval: -time.Second, want: true},
		{name: "leased auto switch owns startup sweep", fetchUsage: true, interval: time.Minute},
		{name: "usage disabled", interval: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := shouldStartStandaloneUsageFetch(test.fetchUsage, test.interval); got != test.want {
				t.Fatalf("shouldStartStandaloneUsageFetch() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestCodexUsageFetchConcurrencyIsBounded(t *testing.T) {
	accountsToFetch := make([]accounts.Account, codexUsageFetchConcurrency*3)
	for i := range accountsToFetch {
		accountsToFetch[i] = accounts.Account{
			ID:       fmt.Sprintf("account-%d", i),
			Provider: accounts.ProviderCodex,
			AuthMode: accounts.AuthModeOAuth,
		}
	}
	started := make(chan struct{}, len(accountsToFetch))
	release := make(chan struct{})
	done := make(chan struct{})
	var active atomic.Int32
	var peak atomic.Int32
	go func() {
		defer close(done)
		_, _ = fetchCodexScoresWithRefresh(context.Background(), accountsToFetch, func(_ context.Context, _ *http.Client, account accounts.Account) (accounts.Account, error) {
			current := active.Add(1)
			for {
				old := peak.Load()
				if current <= old || peak.CompareAndSwap(old, current) {
					break
				}
			}
			started <- struct{}{}
			<-release
			active.Add(-1)
			return account, errors.New("test stops before the usage request")
		})
	}()
	for range codexUsageFetchConcurrency {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("bounded workers did not start")
		}
	}
	select {
	case <-started:
		t.Fatalf("more than %d usage workers started concurrently", codexUsageFetchConcurrency)
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("bounded usage fetch did not finish")
	}
	if got := peak.Load(); got != codexUsageFetchConcurrency {
		t.Fatalf("peak concurrent usage fetches = %d, want %d", got, codexUsageFetchConcurrency)
	}
}

func TestSchedulerAccountsByProviderExcludesNonCodexPools(t *testing.T) {
	all := []accounts.Account{
		{ID: "codex", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth},
		{ID: "claude", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeOAuth},
		{ID: "kimi-oauth", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeOAuth},
		{ID: "kimi-key", Provider: accounts.ProviderKimi, AuthMode: accounts.AuthModeAPIKey},
		{ID: "grok", Provider: accounts.ProviderGrok, AuthMode: accounts.AuthModeOAuth},
		{ID: "antigravity", Provider: accounts.ProviderAntigravity, AuthMode: accounts.AuthModeOAuth},
		{ID: "qwen", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey},
		{ID: "legacy-empty-provider", AuthMode: accounts.AuthModeOAuth},
	}
	codex, claude := schedulerAccountsByProvider(all)
	if len(codex) != 1 || codex[0].ID != "codex" {
		t.Fatalf("Codex scheduler accounts = %+v", codex)
	}
	if len(claude) != 1 || claude[0].ID != "claude" {
		t.Fatalf("Claude scheduler accounts = %+v", claude)
	}

	scores := fallbackScores(all)
	if len(scores) != 1 || scores[0].AccountID != "codex" || scores[0].Provider != accounts.ProviderCodex {
		t.Fatalf("Codex fallback scores = %+v", scores)
	}
}

func TestInitialSchedulerCredentialSnapshotIncludesNonCodexProvidersAtSameRevision(t *testing.T) {
	const (
		generation = uint64(7)
		revision   = uint64(11)
	)
	all := []accounts.Account{
		{ID: "codex", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "codex-token"},
		{ID: "qwen-token:work", Provider: accounts.ProviderQwenAnthropic, AuthMode: accounts.AuthModeAPIKey, Token: "qwen-key"},
	}
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler(fallbackScores(all)))
	initial := initialSchedulerCredentialAccounts(all)
	ref.AdvanceAccountGenerationWithAccounts(generation, revision, initial)

	// The first all-account refresh can legitimately carry the same revision as
	// startup. Its no-op must be safe because startup already fingerprinted the
	// non-Codex credential under its shared scheduler provider.
	if !ref.SyncAccountCredentials(generation, revision, proxy.SchedulerAccounts(all)) {
		t.Fatal("same-revision credential sync was rejected")
	}
	qwen := all[1]
	ref.MarkCredentialExhaustedForSnapshot(
		accounts.ProviderQwenToken, qwen.ID, qwen.CredentialIdentity(), time.Now().Add(time.Hour),
		generation, revision, proxy.SchedulerAccounts(all),
	)
	if _, blocked := ref.ExhaustedUntilFor(accounts.ProviderQwenToken, qwen.ID, ""); !blocked {
		t.Fatal("startup snapshot omitted same-revision Qwen credential")
	}
}

func TestSecretValueUsesFileEnvironmentWithoutOverridingFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tenant-secret")
	if err := os.WriteFile(path, []byte("file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_SECRET", "")
	t.Setenv("TEST_SECRET_FILE", path)
	got, err := secretValue("", "TEST_SECRET", "TEST_SECRET_FILE")
	if err != nil || got != "file-secret" {
		t.Fatalf("secret = %q, %v", got, err)
	}
	got, err = secretValue("flag-secret", "TEST_SECRET", "TEST_SECRET_FILE")
	if err != nil || got != "flag-secret" {
		t.Fatalf("flag secret = %q, %v", got, err)
	}
}

func TestConfigureDefaultLoggerWritesCLIToStateLog(t *testing.T) {
	previous := slog.Default()
	defer slog.SetDefault(previous)

	stateDir := t.TempDir()
	t.Setenv("SUBROUTER_STATE_DIR", stateDir)

	configureDefaultLogger("sr", []string{"status"})
	slog.Info("cli log test", "account", "test@example.com")

	data, err := os.ReadFile(filepath.Join(stateDir, "logs", "subrouter-cli.log"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "cli log test") || !strings.Contains(got, "test@example.com") {
		t.Fatalf("cli log file missing log record:\n%s", got)
	}
}

func TestConfigureDefaultLoggerLeavesServeLoggerAlone(t *testing.T) {
	previous := slog.Default()
	defer slog.SetDefault(previous)

	sentinel := slog.New(slog.NewTextHandler(io.Discard, nil))
	slog.SetDefault(sentinel)

	configureDefaultLogger("subrouter", []string{"serve"})
	if slog.Default() != sentinel {
		t.Fatal("serve should keep the process logger")
	}
}

func TestConfigureDefaultLoggerLeavesReadOnlyCommandsAlone(t *testing.T) {
	previous := slog.Default()
	defer slog.SetDefault(previous)

	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	t.Setenv("SUBROUTER_STATE_DIR", stateDir)
	sentinel := slog.New(slog.NewTextHandler(io.Discard, nil))
	slog.SetDefault(sentinel)

	for _, args := range [][]string{{"codex", "isolation-check", "--json"}, {"error"}, {"errors"}} {
		configureDefaultLogger("subrouter", args)
		if slog.Default() != sentinel {
			t.Fatalf("%v replaced the process logger", args)
		}
		if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%v logger created state: %v", args, err)
		}
	}
}

func TestValidatePublicSubrouterURLRequiresAnHTTPSOrigin(t *testing.T) {
	for _, valid := range []string{
		"",
		"https://sr.example.com",
		"https://sr.example.com/",
		"http://127.0.0.1:31415",
	} {
		if err := validatePublicSubrouterURL(valid); err != nil {
			t.Fatalf("%q: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"https://sr.example.com/path",
		"https://user@sr.example.com",
		"https://sr.example.com?query=1",
		"http://sr.example.com",
	} {
		if err := validatePublicSubrouterURL(invalid); err == nil {
			t.Fatalf("%q was accepted", invalid)
		}
	}
}

func TestNormalizePublicSubrouterURLTrimsFlagValues(t *testing.T) {
	got, err := normalizePublicSubrouterURL("  https://sr.example.com/  ")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://sr.example.com" {
		t.Fatalf("normalized public URL = %q, want https://sr.example.com", got)
	}
}

// resetOpenAICompatibleProviders lets a test call serve after an earlier test,
// or an earlier -count iteration, started a handler and froze the process-wide
// openai-compatible provider declarations.
func resetOpenAICompatibleProviders(t *testing.T) {
	t.Helper()
	proxy.ResetOpenAICompatibleProvidersForTest()
	t.Cleanup(proxy.ResetOpenAICompatibleProvidersForTest)
}

func TestServeRejectsRetiredTailscaleAuth(t *testing.T) {
	t.Setenv("SUBROUTER_TAILSCALE_AUTH", "true")
	err := serve(nil)
	if err == nil || !strings.Contains(err.Error(), "Tailscale peer authentication has been removed") {
		t.Fatalf("serve error = %v", err)
	}
}

func TestServeRejectsRetiredStackLoginFlag(t *testing.T) {
	resetOpenAICompatibleProviders(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	err := serve([]string{"--stack-api-url", "https://stack.example.test", "--public-url", "http://sr.example.com"})
	if err == nil || !strings.Contains(err.Error(), "flag provided but not defined: -stack-api-url") {
		t.Fatalf("serve error = %v, want retired Stack flag error", err)
	}
}

func TestServeRequiresVerifierWhenLegacyStackCutoffExists(t *testing.T) {
	resetOpenAICompatibleProviders(t)
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	t.Setenv("SUBROUTER_STATE_DIR", dir)
	t.Setenv("SUBROUTER_STACK_PROJECT_ID", "")
	t.Setenv("SUBROUTER_STACK_TENANT_KEY_SECRET", "")
	t.Setenv("SUBROUTER_STACK_TENANT_KEY_SECRET_FILE", "")
	if err := os.WriteFile(filepath.Join(dir, "stack-legacy-key-cutoff"), []byte("2026-01-01T00:00:00Z\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, extra := range [][]string{
		nil,
		{"--stack-project-id", " ", "--stack-tenant-key-secret", "0123456789abcdef0123456789abcdef"},
	} {
		args := append([]string{"--addr", "127.0.0.1:-1", "--fetch-usage=false", "--sr-switch-interval=0"}, extra...)
		err := serve(args)
		if err == nil || !strings.Contains(err.Error(), "legacy Stack tenant cutoff requires") {
			t.Fatalf("serve error = %v, want legacy cutoff to fail closed", err)
		}
	}
}

func TestServeDoesNotMigrateLegacyCodexOAuthOnStartup(t *testing.T) {
	resetOpenAICompatibleProviders(t)
	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	t.Setenv("HOME", home)
	t.Setenv("SUBROUTER_STATE_DIR", stateDir)

	legacyStore := accounts.CodexStore{Dir: filepath.Join(home, ".codex-accounts", "accounts")}
	if err := legacyStore.SaveStored(accounts.StoredCodexAccount{
		Email: "legacy@example.test",
		Auth:  testCodexAuth("legacy@example.test", "acct-legacy"),
	}); err != nil {
		t.Fatal(err)
	}

	err := serve([]string{
		"--addr", "127.0.0.1:-1",
		"--fetch-usage=false",
		"--sr-switch-interval=0",
	})
	if err == nil || !strings.Contains(err.Error(), "invalid port") {
		t.Fatalf("serve error = %v, want post-store validation failure", err)
	}

	migrated := filepath.Join(stateDir, "codex", "accounts", "legacy@example.test.json")
	if _, err := os.Stat(migrated); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("serve copied legacy OAuth credential to %s: %v", migrated, err)
	}
	if _, err := os.Stat(filepath.Join(legacyStore.Dir, "legacy@example.test.json")); err != nil {
		t.Fatalf("legacy OAuth credential disappeared: %v", err)
	}
}

func TestSystemdListenFDsParsesCurrentProcess(t *testing.T) {
	env := map[string]string{
		"LISTEN_PID": "123",
		"LISTEN_FDS": "1",
	}
	pid, fdCount, ok, err := systemdListenFDs(123, func(key string) string {
		return env[key]
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ok || pid != 123 || fdCount != 1 {
		t.Fatalf("pid=%d fdCount=%d ok=%v, want pid 123 fdCount 1 ok true", pid, fdCount, ok)
	}
}

func TestSystemdListenFDsIgnoresDifferentProcess(t *testing.T) {
	env := map[string]string{
		"LISTEN_PID": "456",
		"LISTEN_FDS": "2",
	}
	pid, fdCount, ok, err := systemdListenFDs(123, func(key string) string {
		return env[key]
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ok || pid != 456 || fdCount != 2 {
		t.Fatalf("pid=%d fdCount=%d ok=%v, want pid 456 fdCount 2 ok true", pid, fdCount, ok)
	}
}

func TestSystemdListenFDsRejectsInvalidEnv(t *testing.T) {
	env := map[string]string{
		"LISTEN_PID": "123",
		"LISTEN_FDS": "wat",
	}
	if _, _, _, err := systemdListenFDs(123, func(key string) string {
		return env[key]
	}); err == nil {
		t.Fatal("expected invalid LISTEN_FDS error")
	}
}

func TestServeUsesCurrentLocalConfiguration(t *testing.T) {
	resetOpenAICompatibleProviders(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	t.Setenv("SUBROUTER_PROXY_TOKEN", "local-fixture")
	t.Setenv("SUBROUTER_PROXY_TOKEN_FILE", "")
	path := filepath.Join(t.TempDir(), "cloud.json")
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "routing.json"), []byte(`{"credentialSource":"local","localProxyToken":"local-fixture"}`), 0600); err != nil {
		t.Fatal(err)
	}
	err := serve([]string{"--cloud-config", path, "--addr", "127.0.0.1:-1", "--fetch-usage=false"})
	if err == nil || !strings.Contains(err.Error(), "invalid port") {
		t.Fatalf("serve error = %v, want local configuration accepted through listener setup", err)
	}
}

func TestServeRejectsLegacyRoutingConfiguration(t *testing.T) {
	resetOpenAICompatibleProviders(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUBROUTER_STATE_DIR", t.TempDir())
	path := filepath.Join(t.TempDir(), "cloud.json")
	body := []byte(`{"credentialSource":"team","teamId":"fixture","accessToken":"fixture","refreshToken":"fixture","hostedUrl":"https://router.example.test","tenantKey":"srt_0123456789abcdef0123456789abcdef","localProxyToken":"fixture"}`)
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	err := serve([]string{"--cloud-config", path, "--addr", "127.0.0.1:-1", "--fetch-usage=false"})
	if err == nil || !errors.Is(err, errLegacyRoutingConfig) {
		t.Fatalf("serve error = %v, want legacy config rejection", err)
	}
}

func TestServeRejectsRetiredHostedFlags(t *testing.T) {
	for _, name := range []string{"cloud-base-url", "cloud-credential-source"} {
		t.Run(name, func(t *testing.T) {
			err := serve([]string{"--" + name, "fixture", "--public-url", "http://router.example.test"})
			if err == nil || !strings.Contains(err.Error(), "flag provided but not defined: -"+name) {
				t.Fatalf("serve error = %v, want retired flag error", err)
			}
		})
	}
}

func TestServeRejectsRetiredLeaseRequirement(t *testing.T) {
	t.Setenv("SUBROUTER_REQUIRE_SESSION_LEASES", "")
	err := serve([]string{"--require-session-leases", "--addr", "invalid"})
	if err == nil || !strings.Contains(err.Error(), "session leases have been retired") {
		t.Fatalf("serve --require-session-leases error = %v", err)
	}

	t.Setenv("SUBROUTER_REQUIRE_SESSION_LEASES", "1")
	err = serve([]string{"--addr", "invalid"})
	if err == nil || !strings.Contains(err.Error(), "session leases have been retired") {
		t.Fatalf("serve with required leases error = %v", err)
	}
}

func TestRunAcceptsDirectSRCommands(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SUBROUTER_STATE_DIR", filepath.Join(home, ".subrouter"))

	if err := run([]string{"list"}); err != nil {
		t.Fatal(err)
	}
}

func TestSRKeepsSubrouterCommands(t *testing.T) {
	if err := runForProgram("sr", []string{"--help"}); err != nil {
		t.Fatal(err)
	}
}

func TestSRDefaultRunsAccountPicker(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, ".pi", "agent"))
	t.Setenv("SUBROUTER_STATE_DIR", filepath.Join(home, ".subrouter"))

	store := accounts.DefaultCodexStore()
	if err := store.SaveStored(accounts.StoredCodexAccount{
		Email:   "apikey:paid",
		AddedAt: "2026-05-04T00:00:00Z",
		Auth: accounts.CodexAuthFile{
			AuthMode:     "apikey",
			OpenAIAPIKey: "sk-test",
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := runForProgram("sr", nil); err != nil {
		t.Fatal(err)
	}
}

func TestDirectSRCommandNames(t *testing.T) {
	expected := []string{
		"account",
		"accounts",
		"add",
		"add-admin-key",
		"add-api-key",
		"add-key",
		"admin-keys",
		"agy",
		"antigravity",
		"attach-project",
		"breadcrumbs",
		"claude",
		"doctor",
		"error",
		"errors",
		"import",
		"kimi",
		"list",
		"list-admin-keys",
		"ls",
		"pick",
		"qwen",
		"remote",
		"remotes",
		"remove",
		"remove-admin-key",
		"reset",
		"rm",
		"server",
		"servers",
		"sessions",
		"status",
		"storage",
		"tenant",
		"tenants",
		"trace",
		"usage",
		"key-credit",
		"key-credits",
		"whoami",
		"why",
	}
	sort.Strings(expected)
	actual := make([]string, 0, len(directSRCommands))
	for command := range directSRCommands {
		actual = append(actual, command)
	}
	sort.Strings(actual)
	if strings.Join(actual, "\n") != strings.Join(expected, "\n") {
		t.Fatalf("direct sr commands mismatch:\nactual:\n%s\nexpected:\n%s", strings.Join(actual, "\n"), strings.Join(expected, "\n"))
	}
	for _, command := range expected {
		if !isDirectSRCommand(command) {
			t.Fatalf("%s should be a direct sr command", command)
		}
	}
	for _, command := range []string{"serve", "codex", "install-daemon"} {
		if isDirectSRCommand(command) {
			t.Fatalf("%s should stay a subrouter command", command)
		}
	}
}

func TestKimiNamespaceDispatchesThroughExecutableEntrypoints(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, program := range []string{"sr", "subrouter"} {
		if err := runForProgram(program, []string{"kimi", "help"}); err != nil {
			t.Fatalf("%s kimi help: %v", program, err)
		}
	}
}

func TestAntigravityNamespaceDispatchesThroughExecutableEntrypoints(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, program := range []string{"sr", "subrouter"} {
		for _, command := range []string{"agy", "antigravity"} {
			if err := runForProgram(program, []string{command, "help"}); err != nil {
				t.Fatalf("%s %s help: %v", program, command, err)
			}
		}
	}
}

func TestAntigravityHelpDocumentsEnrollment(t *testing.T) {
	for name, text := range map[string]string{
		"sr help":         srHelp,
		"subrouter help":  usageText("subrouter"),
		"management help": antigravityManagementHelp,
	} {
		if !strings.Contains(text, "agy add <label>") || strings.Contains(text, "Launch AGY") {
			t.Fatalf("%s does not describe AGY enrollment only", name)
		}
	}
}

func TestUsageShowsAccountCommandsAtTopLevel(t *testing.T) {
	got := usageText("sr")
	for _, want := range []string{
		"sr server login",
		"sr account",
		"sr add",
		"sr add-key",
		"sr doctor",
		"sr pick",
		"sr server",
		"sr add-admin-key",
		"sr claude",
		"sr serve",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("usage missing %q:\n%s", want, got)
		}
	}
	for _, retired := range []string{"sr switch [email]", "sr gui [email]", "sr setup", "sr cleanup", "sr daemon "} {
		if strings.Contains(got, retired) {
			t.Errorf("usage still lists %q", retired)
		}
	}
	if strings.Contains(got, "sr cx [cx args...]") {
		t.Fatalf("usage should not present cx as the primary nested command:\n%s", got)
	}
}

func TestRetiredCXEntryPoints(t *testing.T) {
	for _, args := range [][]string{{"version"}, {"status"}} {
		if err := runForProgram("cx", args); err == nil || !strings.Contains(err.Error(), "use sr or subrouter") {
			t.Fatalf("cx %v returned %v", args, err)
		}
	}
	if err := runForProgram("subrouter", []string{"cx", "status"}); err == nil {
		t.Fatal("subrouter cx still accepted")
	}
}

func TestDaemonCommandIsRetired(t *testing.T) {
	for _, program := range []string{"sr", "subrouter"} {
		err := runForProgram(program, []string{"daemon", "help"})
		if err == nil || !strings.Contains(err.Error(), `unknown command "daemon"`) {
			t.Errorf("%s daemon help returned %v, want unknown command", program, err)
		}
	}
}
