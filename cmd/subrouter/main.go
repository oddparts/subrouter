package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"oddparts.dev/subrouter/internal/accounting"
	"oddparts.dev/subrouter/internal/accounts"
	agentantigravity "oddparts.dev/subrouter/internal/agents/antigravity"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
	agentgrok "oddparts.dev/subrouter/internal/agents/grok"
	agentkimi "oddparts.dev/subrouter/internal/agents/kimi"
	"oddparts.dev/subrouter/internal/agents/qwensubscription"
	"oddparts.dev/subrouter/internal/proxy"
	"oddparts.dev/subrouter/internal/storepath"
	"oddparts.dev/subrouter/internal/tenant"
	"oddparts.dev/subrouter/internal/transcript"
	"oddparts.dev/subrouter/selectacct"
	"oddparts.dev/subrouter/session"
)

func main() {
	program := filepath.Base(os.Args[0])
	configureDefaultLogger(program, os.Args[1:])
	if err := runForProgram(program, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "subrouter:", err)
		os.Exit(1)
	}
}

func configureDefaultLogger(program string, args []string) {
	// Process-owned commands, including read-only isolation checks, must keep
	// the logger installed by their caller. Creating the CLI file handler calls
	// StateDir and creates durable state as a side effect.
	if shouldKeepProcessLogger(program, args) {
		return
	}
	path := filepath.Join(storepath.StateDir(), "logs", "subrouter-cli.log")
	handler := newCLIFileLogHandler(path)
	slog.SetDefault(slog.New(handler))
}

func shouldKeepProcessLogger(_ string, args []string) bool {
	return isCodexIsolationCheckCommand(args) || isErrorsCommand(args) ||
		(len(args) > 0 && args[0] == "serve")
}

func newCLIFileLogHandler(path string) slog.Handler {
	opts := &slog.HandlerOptions{Level: slog.LevelDebug}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return slog.NewTextHandler(io.Discard, opts)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return slog.NewTextHandler(io.Discard, opts)
	}
	return slog.NewTextHandler(file, opts)
}

// envTrue reports whether an environment variable is set to a truthy value
// ("1", "true", "yes", "on", case-insensitive).
func envTrue(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

const maxSecretFileBytes = 64 << 10

func secretFromEnvironment(valueName, fileName string) (string, error) {
	direct := strings.TrimSpace(os.Getenv(valueName))
	path := strings.TrimSpace(os.Getenv(fileName))
	if direct != "" && path != "" {
		return "", fmt.Errorf("%s and %s cannot both be set", valueName, fileName)
	}
	if path == "" {
		return direct, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", fileName, err)
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", fileName, err)
	}
	if len(body) > maxSecretFileBytes {
		return "", fmt.Errorf("read %s: secret exceeds %d bytes", fileName, maxSecretFileBytes)
	}
	secret := strings.TrimSpace(string(body))
	if secret == "" {
		return "", fmt.Errorf("read %s: secret is empty", fileName)
	}
	return secret, nil
}

func secretValue(explicit, valueName, fileName string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	return secretFromEnvironment(valueName, fileName)
}

func run(args []string) error {
	return runForProgram("subrouter", args)
}

func runForProgram(program string, args []string) error {
	if program == "cx" || program == "cx.exe" {
		return errors.New("cx has been retired; use sr or subrouter")
	}
	if len(args) == 0 {
		if program == "sr" {
			return srForProgram(program, nil)
		}
		usage(program)
		return nil
	}
	if isVersionCommand(args[0]) {
		printVersion(versionOut, program)
		return nil
	}
	switch args[0] {
	case "update":
		return runUpdateCommand(program, args[1:])
	case "rollback":
		return runRollbackCommand(program, args[1:])
	}
	if commandProvider(args[0]) != "" {
		return srForProgram(program, args)
	}
	if program == "sr" &&
		(isDirectSRCommand(args[0]) || strings.Contains(args[0], "@")) {
		return srForProgram(program, args)
	}

	switch args[0] {
	case "serve":
		return serve(args[1:])
	case "accounting-restore":
		if len(args) != 2 || !filepath.IsAbs(args[1]) {
			return errors.New("usage: subrouter accounting-restore /absolute/path/to/accounting")
		}
		return accounting.RotateJournalEpoch(args[1])
	case "probe":
		return probe(args[1:])
	case "accounts":
		return listAccounts()
	case "help", "-h", "--help":
		usage(program)
		return nil
	default:
		if isDirectSRCommand(args[0]) || strings.Contains(args[0], "@") {
			return srForProgram(program, args)
		}
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func probe(args []string) error {
	flags := flag.NewFlagSet("probe", flag.ContinueOnError)
	baseURL := flags.String("url", "http://127.0.0.1:31415", "Subrouter base URL")
	ready := flags.Bool("ready", false, "check readiness instead of liveness")
	timeout := flags.Duration("timeout", 2*time.Second, "health request timeout")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *timeout <= 0 {
		return errors.New("probe timeout must be positive")
	}
	target, err := url.Parse(strings.TrimSpace(*baseURL))
	if err != nil {
		return fmt.Errorf("probe URL: %w", err)
	}
	if target.Scheme != "http" && target.Scheme != "https" {
		return fmt.Errorf("probe URL uses unsupported scheme %q", target.Scheme)
	}
	if target.Host == "" {
		return errors.New("probe URL has no host")
	}
	target.Path = "/_subrouter/health"
	if *ready {
		target.Path = "/_subrouter/ready"
	}
	target.RawPath = ""
	target.RawQuery = ""
	target.Fragment = ""
	client := &http.Client{Timeout: *timeout}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return fmt.Errorf("probe %s: %w", target.Redacted(), err)
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("probe %s: %w", target.Redacted(), err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("probe %s returned status %d", target.Redacted(), response.StatusCode)
	}
	return nil
}

var directSRCommands = map[string]struct{}{
	"add":              {},
	"add-admin-key":    {},
	"add-api-key":      {},
	"add-key":          {},
	"admin-keys":       {},
	"agy":              {},
	"antigravity":      {},
	"account":          {},
	"accounts":         {},
	"attach-project":   {},
	"breadcrumbs":      {},
	"claude":           {},
	"doctor":           {},
	"error":            {},
	"errors":           {},
	"key-credit":       {},
	"key-credits":      {},
	"import":           {},
	"kimi":             {},
	"list":             {},
	"list-admin-keys":  {},
	"ls":               {},
	"pick":             {},
	"qwen":             {},
	"remove":           {},
	"remove-admin-key": {},
	"remote":           {},
	"remotes":          {},
	"reset":            {},
	"rm":               {},
	"server":           {},
	"servers":          {},
	"sessions":         {},
	"status":           {},
	"storage":          {},
	"tenant":           {},
	"tenants":          {},
	"trace":            {},
	"whoami":           {},
	"usage":            {},
	"why":              {},
}

func isDirectSRCommand(command string) bool {
	_, ok := directSRCommands[command]
	return ok
}

func serve(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := flags.String("addr", "127.0.0.1:31415", "listen address")
	localDataSocket := flags.String("local-data-socket", "", "private mode-0600 Unix socket for local credential-bearing requests")
	upstreamRaw := flags.String("upstream", "", "force one upstream base URL for all accounts")
	codexUpstreamRaw := flags.String("codex-upstream", "https://chatgpt.com/backend-api/codex", "Codex subscription upstream base URL")
	apiUpstreamRaw := flags.String("api-upstream", "https://api.openai.com", "OpenAI API-key upstream base URL")
	claudeUpstreamRaw := flags.String("claude-upstream", "https://api.anthropic.com", "Claude subscription upstream base URL")
	kimiUpstreamRaw := flags.String("kimi-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderKimi), "Kimi For Coding upstream base URL")
	zaiUpstreamRaw := flags.String("zai-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderZAI), "Z.AI coding upstream base URL")
	openRouterUpstreamRaw := flags.String("openrouter-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderOpenRouter), "OpenRouter upstream base URL")
	deepSeekUpstreamRaw := flags.String("deepseek-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderDeepSeek), "DeepSeek upstream base URL")
	togetherUpstreamRaw := flags.String("together-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderTogether), "Together AI upstream base URL")
	fireworksUpstreamRaw := flags.String("fireworks-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderFireworks), "Fireworks AI upstream base URL")
	openCodeZenUpstreamRaw := flags.String("opencode-zen-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderOpenCodeZen), "OpenCode Zen upstream base URL")
	grokUpstreamRaw := flags.String("grok-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderGrok), "xAI Grok upstream base URL")
	grokSubscriptionUpstreamRaw := flags.String("grok-subscription-upstream", "https://cli-chat-proxy.grok.com/v1", "Grok subscription (OAuth) upstream base URL")
	var admissionLimitRaw stringList
	flags.Var(&admissionLimitRaw, "admission-limit", "physical requests per account/model as provider/model=1..64 (repeatable; default 6), e.g. claude/haiku=16")
	var openAICompatibleRaw stringList
	flags.Var(&openAICompatibleRaw, "openai-compatible", "declare an OpenAI-compatible provider as name=BASE_URL (repeatable); aliases may follow the name as name|alias=BASE_URL")
	qwenAnthropicUpstreamRaw := flags.String("qwen-anthropic-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderQwenAnthropic), "Alibaba Model Studio Token Plan Anthropic-protocol upstream base URL (Beijing: https://token-plan.cn-beijing.maas.aliyuncs.com/apps/anthropic)")
	qwenTokenUpstreamRaw := flags.String("qwen-token-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderQwenToken), "Alibaba Model Studio Token Plan upstream base URL (Beijing: https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1)")
	qwenOAuthUpstreamRaw := flags.String("qwen-oauth-upstream", qwensubscription.DefaultUpstream, "Qwen.ai Plus/Pro upstream base URL")
	qwenUpstreamRaw := flags.String("qwen-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderQwen), "Alibaba Model Studio Coding Plan upstream base URL (Beijing: https://coding.dashscope.aliyuncs.com/v1)")
	geminiUpstreamRaw := flags.String("gemini-upstream", proxy.ProviderDefaultUpstream(accounts.ProviderGemini), "Gemini Developer API base URL")
	geminiPaidFallback := flags.Bool("gemini-paid-fallback", false, "allow Gemini subscription quota refusals to use a metered key for the same model")
	antigravityUpstreamRaw := flags.String("antigravity-upstream", "https://daily-cloudcode-pa.googleapis.com", "Antigravity subscription upstream base URL")
	sessionPath := flags.String("sessions", session.DefaultStorePath(), "session assignment store")
	releaseStatePath := flags.String("release-state", os.Getenv("SUBROUTER_RELEASE_STATE"), "release state JSON file; when set, /_subrouter/health reports it as \"release\" (env SUBROUTER_RELEASE_STATE)")
	transcriptDir := flags.String("transcripts", "", "directory for raw Subrouter transcript JSONL files")
	srSwitchInterval := defaultSRSwitchInterval
	flags.DurationVar(&srSwitchInterval, "sr-switch-interval", defaultSRSwitchInterval, "interval for refreshing OAuth usage scores used by routing; non-positive disables scheduled refresh")
	flags.Float64Var(&selectacct.MinNewSessionHeadroom, "min-new-session-headroom", selectacct.MinNewSessionHeadroom, "headroom fraction (0-1) an account needs to take a new session; lower spreads new sessions over more accounts")
	resetCreditInterval := flags.Duration("reset-credit-interval", time.Hour, "how often to check cooked accounts for a rate-limit reset credit worth spending now (early in the weekly window, or expiring before the next chance); non-positive disables")
	resetCreditAutospendRaw := flags.String("reset-credit-autospend", string(proxy.ResetCreditAutospendWarn), "what the reset-credit sweep does with a credit worth spending now (early cook, expiring before the next chance, or a blocked Codex pool with demand): off (evaluate nothing), warn (log it and show reset_advice in /_subrouter/usage-status, spend nothing), or spend (redeem it). The redeem lock is per process: two hosts in spend mode that share accounts could both redeem for the same reset")
	usageScoreTTL := flags.Duration("usage-score-ttl", 30*time.Second, "maximum age for usage scores before account selection refreshes them; 0 disables")
	shutdownTimeout := flags.Duration("shutdown-timeout", 10*time.Minute, "maximum time to drain in-flight proxy requests after SIGTERM/SIGINT")
	adminToken := flags.String("admin-token", "", "admin token required for non-loopback _subrouter endpoints; defaults to SUBROUTER_ADMIN_TOKEN")
	accountImportToken := flags.String("account-import-token", "", "token limited to protected account import; defaults to SUBROUTER_ACCOUNT_IMPORT_TOKEN")
	retiredLeaseRequirement := flags.Bool("require-session-leases", false, "retired; configure a pool key")
	maxBodyBytes := flags.Int64("max-body-bytes", 1<<20, "max JSON request body bytes to inspect for session IDs")
	fetchUsage := flags.Bool("fetch-usage", true, "fetch Codex usage on startup for account selection")
	multiTenant := flags.Bool("multi-tenant", false, "reject unknown srt_ tenant keys even before the first tenant exists; tenant routing itself activates automatically once tenants exist")
	publicURL := flags.String("public-url", "", "public origin accepted in admin requests; defaults to SUBROUTER_PUBLIC_URL")
	stackProjectID := flags.String("stack-project-id", "", "existing project ID for rejecting expired legacy tenant keys")
	stackTenantKeySecret := flags.String("stack-tenant-key-secret", "", "existing key secret for rejecting expired legacy tenant keys")
	cloudConfigPath := flags.String("cloud-config", "", "locate routing settings next to an old config path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *retiredLeaseRequirement || envTrue("SUBROUTER_REQUIRE_SESSION_LEASES") {
		return errors.New("session leases have been retired; configure pool keys before starting Subrouter")
	}
	if envTrue("SUBROUTER_TAILSCALE_AUTH") {
		return errors.New("Tailscale peer authentication has been removed; configure an admin token and remove SUBROUTER_TAILSCALE_AUTH")
	}
	admissionLimits, err := proxy.ParseAdmissionLimits(admissionLimitRaw)
	if err != nil {
		return err
	}
	if selectacct.MinNewSessionHeadroom <= 0 || selectacct.MinNewSessionHeadroom >= 1 {
		return fmt.Errorf("--min-new-session-headroom must be between 0 and 1, got %v", selectacct.MinNewSessionHeadroom)
	}
	resetCreditAutospend, err := proxy.ParseResetCreditAutospend(*resetCreditAutospendRaw)
	if err != nil {
		return err
	}
	*adminToken, err = secretValue(*adminToken, "SUBROUTER_ADMIN_TOKEN", "SUBROUTER_ADMIN_TOKEN_FILE")
	if err != nil {
		return err
	}
	*accountImportToken, err = secretValue(*accountImportToken, "SUBROUTER_ACCOUNT_IMPORT_TOKEN", "SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE")
	if err != nil {
		return err
	}
	if *publicURL == "" {
		*publicURL = strings.TrimSpace(os.Getenv("SUBROUTER_PUBLIC_URL"))
	}
	*stackProjectID = strings.TrimSpace(*stackProjectID)
	if *stackProjectID == "" {
		*stackProjectID = strings.TrimSpace(os.Getenv("SUBROUTER_STACK_PROJECT_ID"))
	}
	*stackTenantKeySecret, err = secretValue(*stackTenantKeySecret, "SUBROUTER_STACK_TENANT_KEY_SECRET", "SUBROUTER_STACK_TENANT_KEY_SECRET_FILE")
	if err != nil {
		return err
	}
	tenantRegistry := tenant.NewRegistry(storepath.StateDir())
	stackCutoff, err := tenantRegistry.LegacyCredentialCutoff()
	if err != nil {
		return fmt.Errorf("read legacy Stack tenant cutoff: %w", err)
	}
	if !stackCutoff.IsZero() || *stackProjectID != "" || *stackTenantKeySecret != "" {
		if *stackProjectID == "" || len(*stackTenantKeySecret) < 32 {
			return errors.New("legacy Stack tenant cutoff requires the existing project ID and tenant key secret")
		}
	}
	*publicURL, err = normalizePublicSubrouterURL(*publicURL)
	if err != nil {
		return err
	}

	var upstream *url.URL
	if *upstreamRaw != "" {
		var err error
		upstream, err = url.Parse(*upstreamRaw)
		if err != nil {
			return err
		}
	}
	codexUpstream, err := url.Parse(*codexUpstreamRaw)
	if err != nil {
		return err
	}
	apiUpstream, err := url.Parse(*apiUpstreamRaw)
	if err != nil {
		return err
	}
	claudeUpstream, err := url.Parse(*claudeUpstreamRaw)
	if err != nil {
		return err
	}
	kimiUpstream, err := url.Parse(*kimiUpstreamRaw)
	if err != nil {
		return err
	}
	zaiUpstream, err := url.Parse(*zaiUpstreamRaw)
	if err != nil {
		return err
	}
	openRouterUpstream, err := url.Parse(*openRouterUpstreamRaw)
	if err != nil {
		return err
	}
	deepSeekUpstream, err := url.Parse(*deepSeekUpstreamRaw)
	if err != nil {
		return err
	}
	togetherUpstream, err := url.Parse(*togetherUpstreamRaw)
	if err != nil {
		return err
	}
	fireworksUpstream, err := url.Parse(*fireworksUpstreamRaw)
	if err != nil {
		return err
	}
	openCodeZenUpstream, err := url.Parse(*openCodeZenUpstreamRaw)
	if err != nil {
		return err
	}
	grokUpstream, err := url.Parse(*grokUpstreamRaw)
	if err != nil {
		return err
	}
	grokSubscriptionUpstream, err := url.Parse(*grokSubscriptionUpstreamRaw)
	if err != nil {
		return err
	}
	qwenOAuthUpstream, err := url.Parse(*qwenOAuthUpstreamRaw)
	if err != nil {
		return err
	}
	qwenUpstream, err := url.Parse(*qwenUpstreamRaw)
	if err != nil {
		return err
	}
	qwenTokenUpstream, err := url.Parse(*qwenTokenUpstreamRaw)
	if err != nil {
		return err
	}
	qwenAnthropicUpstream, err := url.Parse(*qwenAnthropicUpstreamRaw)
	if err != nil {
		return err
	}
	declaredProviders := make([]proxy.OpenAICompatibleProvider, 0, len(openAICompatibleRaw))
	for _, raw := range openAICompatibleRaw {
		declared, parseErr := proxy.ParseOpenAICompatibleFlag(raw)
		if parseErr != nil {
			return parseErr
		}
		declaredProviders = append(declaredProviders, declared)
	}
	if err := proxy.ConfigureOpenAICompatibleProviders(declaredProviders); err != nil {
		return err
	}
	geminiUpstream, err := url.Parse(*geminiUpstreamRaw)
	if err != nil {
		return err
	}
	antigravityUpstream, err := url.Parse(*antigravityUpstreamRaw)
	if err != nil {
		return err
	}

	config, err := loadRoutingConfigAt(*cloudConfigPath)
	if err != nil {
		return err
	}
	localProxyToken := routingServerProxyToken(config)
	configuredProxyToken, err := secretFromEnvironment("SUBROUTER_PROXY_TOKEN", "SUBROUTER_PROXY_TOKEN_FILE")
	if err != nil {
		return err
	}
	if configuredProxyToken != "" {
		if localProxyToken != "" && localProxyToken != configuredProxyToken {
			return errors.New("configured proxy secret does not match the local routing proxy secret")
		}
		localProxyToken = configuredProxyToken
	}
	codexOverloadConfig, err := codexOverloadFailoverConfigFromEnvironment()
	if err != nil {
		return err
	}
	if codexOverloadConfig.Enabled {
		slog.Info("codex overload account failover enabled", "max_accounts", codexOverloadConfig.MaxAccounts, "mark_ttl", codexOverloadConfig.MarkTTL)
	}
	// Claude overload stays on the session's account (its prompt cache lives
	// there) unless SUBROUTER_CLAUDE_OVERLOAD_REROUTE=1 opts in to one reroute.
	claudeOverloadReroute := envTrue("SUBROUTER_CLAUDE_OVERLOAD_REROUTE")
	if claudeOverloadReroute {
		slog.Info("claude overload reroute enabled")
	}
	// How long an overloaded Claude request waits it out on its account.
	claudeOverloadRetry, err := claudeOverloadRetryConfigFromEnvironment()
	if err != nil {
		return err
	}
	outboundTransport := proxy.NewOutboundTransport()

	store, err := session.NewStore(*sessionPath)
	if err != nil {
		return err
	}

	// Serving must not perform the account manager's one-time legacy-store
	// migration. Account-manager commands own that import, while a daemon
	// startup may only inspect the effective source and enforce isolation.
	codexStore := accounts.DefaultCodexStoreForReadOnlyInspection()
	// Serving traffic is credential-read-only with respect to the daemon user's
	// interactive Codex login. Stored credentials may refresh for proxy routing,
	// but only explicit account-manager commands may replace auth.json.
	codexStore.DisableActiveAuthSync = true
	// A serving process cannot safely rotate a legacy refresh-token chain whose
	// independence from interactive auth is unknown. Account-manager commands
	// provide the explicit isolated re-enrollment path for both local and shared
	// stores, so serve fails closed until each legacy account is re-added.
	codexStore.RequireIsolatedOAuth = true
	claudeStore := agentclaude.DefaultStoreForReadOnlyInspection()
	oauthSources := []proxy.OAuthAccountSource{
		agentkimi.ServingStore(), agentgrok.DefaultStore(), qwensubscription.Store{}, agentantigravity.ServingStore(),
	}
	var accountRef *proxy.AccountRef
	var accountGeneration uint64
	var credentialRevision uint64
	var initialAccounts []accounts.Account
	var codexAccounts, claudeAccounts []accounts.Account
	// Host claims are opt-in through SUBROUTER_HOST_ID. Stamping every
	// account up front makes a state copy taken from this host refuse to
	// refresh on another one instead of burning the chain (#129).
	if claimed, err := codexStore.ClaimUnclaimedOAuth(); err != nil {
		slog.Warn("codex host claim stamping failed", "host", accounts.LocalHostID(), "error", err)
	} else if claimed > 0 {
		slog.Info("codex host claims stamped", "host", accounts.LocalHostID(), "accounts", claimed)
	}
	accountRef, err = proxy.OpenAccountRefWithSources(context.Background(), codexStore, claudeStore, &http.Client{
		Timeout:   15 * time.Second,
		Transport: outboundTransport,
	}, oauthSources)
	if err != nil {
		return err
	}
	var generation, revision uint64
	initialAccounts, generation, revision = accountRef.CredentialSnapshot()
	accountGeneration = generation
	credentialRevision = revision
	codexAccounts, claudeAccounts = schedulerAccountsByProvider(initialAccounts)
	// Start with optimistic fallback scores so the proxy begins accepting
	// connections immediately. Blocking startup on a synchronous usage fetch
	// (an OAuth refresh per account) stalls socket-activated connections during
	// a deploy restart, so the real scores are fetched in the background and
	// swapped in once ready. Per-request 401/429 failover covers the brief
	// window before fresh scores land.
	schedulerRef := selectacct.NewSchedulerRef(selectacct.NewScheduler(fallbackScores(codexAccounts)))
	schedulerRef.AdvanceAccountGenerationWithAccounts(accountGeneration, credentialRevision, initialSchedulerCredentialAccounts(initialAccounts))
	// Route Claude on the previous worker's saved windows until the first live
	// sweep; without them every Claude account reads as fully healthy at
	// start. This runs before the Codex startup score tasks begin, so it can
	// neither overwrite their fresh scores nor invalidate their publication.
	if seeded := (proxy.Server{AccountRef: accountRef, SchedulerRef: schedulerRef, Logger: slog.Default()}).SeedScoresFromRestoredUsage(time.Now()); seeded > 0 {
		slog.Info("seeded Claude usage scores from the saved snapshot", "accounts", seeded)
	}
	activeGenerationCtx, stopActiveGenerationTasks := context.WithCancel(context.Background())
	defer stopActiveGenerationTasks()
	autoSwitchScoresEnabled := srSwitchInterval > 0 && *fetchUsage
	startupScores := &startupScoreReadiness{
		required: autoSwitchScoresEnabled && requiresStartupScoreReadiness(initialAccounts),
	}
	var sharedScoreStore *srUsageScoreStore
	if autoSwitchScoresEnabled {
		sharedScoreStore = newSRUsageScoreStore(storepath.StateDir())
	}
	// With auto-switch enabled its immediate, leased sweep is the startup fetch.
	// Running this standalone fetch too would duplicate every usage request and,
	// during a container rollout, bypass the cross-worker lease entirely. Keep
	// the standalone path for interval=0, where auto-switch is intentionally off.
	if shouldStartStandaloneUsageFetch(*fetchUsage, srSwitchInterval) {
		scoreRevision := schedulerRef.ScoreRevision()
		go func() {
			fetchedScores, successful := fetchCodexScoresWithAccountRef(context.Background(), accountRef, codexAccounts)
			loaded, generation, revision := accountRef.CredentialSnapshot()
			schedulerRef.SyncAccountCredentials(generation, revision, proxy.SchedulerAccounts(loaded))
			if successful > 0 {
				if !schedulerRef.SetForAccountGenerationAtScoreRevision(
					selectacct.NewScheduler(fetchedScores), accountGeneration, scoreRevision,
				) {
					slog.Debug("initial usage score fetch discarded after account reload")
				}
			} else {
				slog.Warn("initial usage score fetch skipped", "reason", "no fresh OAuth usage scores")
			}
		}()
	}
	metricsToken, err := secretFromEnvironment("SUBROUTER_METRICS_TOKEN", "SUBROUTER_METRICS_TOKEN_FILE")
	if err != nil {
		return err
	}
	exportToken, err := secretFromEnvironment("SUBROUTER_EXPORT_TOKEN", "SUBROUTER_EXPORT_TOKEN_FILE")
	if err != nil {
		return err
	}
	correlationKey, err := secretFromEnvironment("SUBROUTER_CORRELATION_KEY", "SUBROUTER_CORRELATION_KEY_FILE")
	if err != nil {
		return err
	}
	telemetryKeys := []string{metricsToken, exportToken, correlationKey}
	serviceKeys := []string{localProxyToken, *adminToken, *accountImportToken, *stackTenantKeySecret}
	for i, secret := range telemetryKeys {
		if secret == "" {
			continue
		}
		if slices.Contains(serviceKeys, secret) || slices.Contains(telemetryKeys[:i], secret) {
			return errors.New("telemetry credentials must be distinct from each other and service credentials")
		}
	}
	var recorder *accounting.Recorder
	if envTrue("SUBROUTER_ACCOUNTING") {
		journal, openErr := accounting.OpenJournal(filepath.Join(filepath.Dir(*sessionPath), "accounting"), accounting.JournalOptions{})
		if openErr != nil {
			slog.Error("accounting journal unavailable", "error", openErr)
		} else {
			recorder = accounting.NewRecorder(journal)
			recorder.SetCorrelationKey([]byte(correlationKey))
			defer func() {
				if err := recorder.Close(); err != nil {
					slog.Error("accounting journal failed to close", "error", err)
				}
			}()
		}
	}
	tokenUsage := proxy.NewTokenUsageRecorder(filepath.Join(filepath.Dir(*sessionPath), "token-usage.jsonl"))
	// Not activeGenerationCtx: a retiring worker still finishes its streams,
	// and their usage must keep flushing until the process exits.
	tokenUsageCtx, stopTokenUsage := context.WithCancel(context.Background())
	defer stopTokenUsage()
	tokenUsage.RunFlushLoop(tokenUsageCtx)
	// Same lifetime as token usage: a retiring worker still records the
	// failures of the streams it finishes.
	errorEvents := proxy.NewErrorEventLog(filepath.Join(filepath.Dir(*sessionPath), "error-events.jsonl"), slog.Default())
	go errorEvents.Run(tokenUsageCtx)

	server := proxy.Server{
		AdmissionLimits:          admissionLimits,
		StreamDrops:              &proxy.StreamDropStats{},
		TokenUsage:               tokenUsage,
		Accounting:               recorder,
		MetricsToken:             metricsToken,
		AccountingExportToken:    exportToken,
		AccountingTenants:        tenantRegistry,
		AccountingExportPool:     strings.TrimSpace(os.Getenv("SUBROUTER_EXPORT_POOL")),
		ErrorEvents:              errorEvents,
		Traffic:                  proxy.NewTrafficStats(time.Now()),
		ReleaseStatePath:         strings.TrimSpace(*releaseStatePath),
		Upstream:                 upstream,
		CodexUpstream:            codexUpstream,
		APIUpstream:              apiUpstream,
		ClaudeUpstream:           claudeUpstream,
		KimiUpstream:             kimiUpstream,
		ZAIUpstream:              zaiUpstream,
		OpenRouterUpstream:       openRouterUpstream,
		DeepSeekUpstream:         deepSeekUpstream,
		TogetherUpstream:         togetherUpstream,
		FireworksUpstream:        fireworksUpstream,
		OpenCodeZenUpstream:      openCodeZenUpstream,
		GrokUpstream:             grokUpstream,
		GrokSubscriptionUpstream: grokSubscriptionUpstream,
		QwenUpstream:             qwenUpstream,
		QwenOAuthUpstream:        qwenOAuthUpstream,
		QwenTokenUpstream:        qwenTokenUpstream,
		QwenAnthropicUpstream:    qwenAnthropicUpstream,
		AntigravityUpstream:      antigravityUpstream,
		GeminiUpstream:           geminiUpstream,
		GeminiPaidFallback:       *geminiPaidFallback,
		LegacyStoreAttestation:   strings.TrimSpace(*localDataSocket) == "" && !envTrue("SUBROUTER_PRIVATE_DATA_ROUTER"),
		Accounts:                 nil,
		AccountRef:               accountRef,
		ModelMetadata:            proxy.NewModelMetadata(),
		Sessions:                 store,
		SchedulerRef:             schedulerRef,
		UsageScoreTTL:            usageScoreTTLForServe(*fetchUsage, *usageScoreTTL),
		ReadyCheck:               startupScores.check,
		Transport:                outboundTransport,
		Logger:                   slog.Default(),
		Lifecycle:                proxy.NewLifecycle(),
		AdminToken:               *adminToken,
		PublicURL:                *publicURL,
		AccountImportToken:       *accountImportToken,
		ForwardSessionHeaders:    envTrue("SUBROUTER_FORWARD_SESSION_HEADERS"),
		LocalProxyToken:          localProxyToken,
		MaxBodyBytes:             *maxBodyBytes,
		CodexCapacityEventsPath:  filepath.Join(filepath.Dir(*sessionPath), "codex-capacity-events.jsonl"),
		CodexOverloadFailover:    codexOverloadConfig,
		ClaudeOverloadReroute:    claudeOverloadReroute,
		ClaudeOverloadRetry:      claudeOverloadRetry,
		Transcripts:              transcript.NewRecorder(*transcriptDir),

		ClaudeCodeClassifyWithSessionModel: envTrue("SUBROUTER_CLAUDE_CODE_CLASSIFY_WITH_SESSION_MODEL"),
	}
	if err := server.ValidateCredentialUpstreams(); err != nil {
		return err
	}
	if autoSwitchScoresEnabled {
		fetchScores := func(ctx context.Context, candidates []accounts.Account) ([]selectacct.Score, int) {
			scores, successful := fetchCodexScoresWithAccountRef(ctx, accountRef, candidates)
			loaded, generation, revision := accountRef.CredentialSnapshot()
			schedulerRef.SyncAccountCredentials(generation, revision, proxy.SchedulerAccounts(loaded))
			return scores, successful
		}
		go func() {
			if err := ensureStartupScores(activeGenerationCtx, startupScoreConfig{
				Interval:         srSwitchInterval,
				AccountsSnapshot: accountRef.Snapshot,
				RefreshAccounts: func() error {
					loaded, generation, err := accountRef.ReloadSnapshot()
					if err != nil {
						return err
					}
					_, _, revision := accountRef.CredentialSnapshot()
					schedulerRef.AdvanceAccountGenerationWithAccounts(
						generation, revision, proxy.SchedulerAccounts(loaded),
					)
					return nil
				},
				SchedulerRef:     schedulerRef,
				FetchScores:      fetchScores,
				Store:            sharedScoreStore,
				RetryFailedSweep: true,
			}); err != nil && activeGenerationCtx.Err() == nil {
				slog.Error("startup Codex usage scores unavailable", "error", err)
				return
			}
			if activeGenerationCtx.Err() == nil {
				startupScores.ready.Store(true)
			}
		}()
		go runSRAutoSwitch(activeGenerationCtx, srAutoSwitchConfig{
			Interval:             srSwitchInterval,
			AccountsSnapshotFunc: accountRef.Snapshot,
			Sessions:             store,
			SchedulerRef:         schedulerRef,
			Logger:               slog.Default(),
			FetchScores:          fetchScores,
			Lease:                newSRAutoSwitchLease(storepath.StateDir()),
			DelayFirstSweep:      true,
			ScoreSnapshots:       sharedScoreStore,
		})
	} else if srSwitchInterval > 0 {
		slog.Info("sr auto-switch disabled because usage fetching is disabled", "interval", srSwitchInterval.String())
	}

	// A server with no import credential rejects every `sr add`, and no other
	// signal reports it: ordinary admin reads stay open, health stays green, and
	// the accounts already on disk keep serving traffic. Say it once at startup
	// so the gap is visible when it appears rather than when someone next needs
	// to onboard an account.
	if !*multiTenant && server.AccountImportState() == proxy.AccountImportDisabled {
		slog.Warn(
			"account import is disabled: no admin or account-import credential is configured, so this server rejects every sr add",
			"fix", "set SUBROUTER_ACCOUNT_IMPORT_TOKEN_FILE and SUBROUTER_ADMIN_TOKEN_FILE in the server configuration",
		)
	}

	// Keep usage scores fresh off the request path: idle pools stay scored and
	// busy pools rarely hand a stale-score refresh to a request. The loop ends
	// when this worker retires or shuts down (activeGenerationCtx) or drains.
	go server.RunUsageScoreRefresher(activeGenerationCtx)
	go server.RunModelMetadata(activeGenerationCtx)

	// Find reset credits worth spending now (see proxy.planResetCreditSpends)
	// and, per --reset-credit-autospend, log them (warn, the default) or
	// redeem them (spend). Off with --fetch-usage=false, since it reads live
	// usage, and whenever tenant routing is active: --multi-tenant, or tenants
	// exist (checked each sweep, so a tenant added later stops it too). An
	// unreadable registry counts as active.
	if *fetchUsage && !*multiTenant {
		tenantRoutingActive := func() bool {
			tenants, err := tenantRegistry.List()
			return err != nil || len(tenants) > 0
		}
		go server.RunResetCreditSpender(activeGenerationCtx, resetCreditAutospend, *resetCreditInterval, tenantRoutingActive)
	}
	multiTenantHandler := &proxy.MultiTenant{
		Base:                 server,
		Registry:             tenantRegistry,
		TranscriptDir:        *transcriptDir,
		Enabled:              *multiTenant,
		StackProjectID:       *stackProjectID,
		StackTenantKeySecret: []byte(*stackTenantKeySecret),
		StackLegacyKeyCutoff: stackCutoff,
	}
	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           multiTenantHandler.Handler(server.Handler()),
		ConnContext:       proxy.LocalDataConnContext,
		ReadHeaderTimeout: 10 * time.Second,
		// Limit idle connections without interrupting accepted requests.
		IdleTimeout: workerIdleTimeout,
	}
	subscriptionDone := make(chan struct{})
	go func() {
		defer close(subscriptionDone)
		multiTenantHandler.RunSubscriptionMetadataRefresher(activeGenerationCtx)
	}()

	if upstream != nil {
		slog.Info("subrouter listening", "addr", *addr, "upstream", upstream.String(), "codex_accounts", len(codexAccounts), "claude_accounts", len(claudeAccounts), "transcripts", *transcriptDir)
	} else {
		slog.Info("subrouter listening", "addr", *addr, "codex_upstream", codexUpstream.String(), "api_upstream", apiUpstream.String(), "claude_upstream", claudeUpstream.String(), "codex_accounts", len(codexAccounts), "claude_accounts", len(claudeAccounts), "transcripts", *transcriptDir)
	}
	serveErr := listenAndServeWithSignalsAndLocalSocket(httpServer, *localDataSocket, server.Lifecycle, *shutdownTimeout, slog.Default(), stopActiveGenerationTasks)
	stopActiveGenerationTasks()
	<-subscriptionDone
	if err := tokenUsage.Flush(); err != nil {
		slog.Warn("token usage flush at shutdown failed", "error", err)
	}
	// Transcript events are buffered; write them out once the server has
	// drained so a graceful stop loses nothing.
	if err := errors.Join(server.Transcripts.Close(), multiTenantHandler.CloseTranscripts()); err != nil {
		slog.Error("transcript flush on shutdown failed", "error", err)
	}
	return serveErr
}

func schedulerAccountsByProvider(all []accounts.Account) (codex, claude []accounts.Account) {
	for _, account := range all {
		switch account.Provider {
		case accounts.ProviderCodex:
			codex = append(codex, account)
		case accounts.ProviderClaude:
			claude = append(claude, account)
		}
	}
	return codex, claude
}

func initialSchedulerCredentialAccounts(all []accounts.Account) []accounts.Account {
	return proxy.SchedulerAccounts(all)
}

// requiresStartupScoreReadiness keeps non-Codex-only servers available. The
// startup scorer intentionally ignores API-key and non-Codex accounts, so an
// empty Codex OAuth set has no score sweep that can make the server ready.
func requiresStartupScoreReadiness(all []accounts.Account) bool {
	return len(codexOAuthAccounts(all)) > 0
}

func validatePublicSubrouterURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("--public-url or SUBROUTER_PUBLIC_URL must be an origin such as https://sr.example.com")
	}
	host := strings.ToLower(parsed.Hostname())
	ip := net.ParseIP(host)
	loopback := host == "localhost" || (ip != nil && ip.IsLoopback())
	if parsed.Scheme != "https" &&
		!(parsed.Scheme == "http" && loopback) {
		return errors.New("--public-url or SUBROUTER_PUBLIC_URL must use HTTPS, except on loopback")
	}
	return nil
}

func normalizePublicSubrouterURL(raw string) (string, error) {
	normalized := strings.TrimSpace(raw)
	if err := validatePublicSubrouterURL(normalized); err != nil {
		return "", err
	}
	return strings.TrimSuffix(normalized, "/"), nil
}

// workerIdleTimeout bounds idle connections between requests.
const workerIdleTimeout = 620 * time.Second

func listenAndServeWithSignalsAndLocalSocket(server *http.Server, socket string, lifecycle *proxy.Lifecycle, shutdownTimeout time.Duration, logger *slog.Logger, stopActiveGenerationTasks ...func()) error {
	socket = filepath.Clean(strings.TrimSpace(socket))
	if socket == "." || socket == "" {
		return listenAndServeWithSignals(server, lifecycle, shutdownTimeout, logger, stopActiveGenerationTasks...)
	}
	listener, err := openPrivateLocalDataListener(socket)
	if err != nil {
		return fmt.Errorf("local-data-socket: %w", err)
	}
	defer func() {
		_ = listener.Close()
	}()
	localErrCh := make(chan error, 1)
	go func() {
		serveErr := server.Serve(listener)
		if errors.Is(serveErr, http.ErrServerClosed) || errors.Is(serveErr, net.ErrClosed) {
			serveErr = nil
		}
		localErrCh <- serveErr
	}()
	return listenAndServeWithSignalsExtra(server, lifecycle, shutdownTimeout, logger, localErrCh, stopActiveGenerationTasks...)
}

func openPrivateLocalDataListener(socket string) (net.Listener, error) {
	if !filepath.IsAbs(socket) || socket == string(filepath.Separator) {
		return nil, errors.New("path must be absolute")
	}
	parent, err := validatePrivateLocalServingStorePath(filepath.Dir(socket), true)
	if err != nil || parent != filepath.Dir(socket) {
		return nil, errors.New("parent must be canonical, current-user-owned, and not group/world writable")
	}
	parentInfo, err := os.Stat(parent)
	if err != nil {
		return nil, err
	}
	lease, err := acquireLocalDataSocketLease(socket)
	if err != nil {
		return nil, err
	}
	releaseLease := true
	defer func() {
		if releaseLease {
			_ = lease.Close()
		}
	}()
	if !lease.parentMatches(parentInfo) {
		return nil, errors.New("local data socket parent changed during lease acquisition")
	}
	if err := lease.removeStaleSocket(); err != nil {
		return nil, err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	if unixListener, ok := listener.(*net.UnixListener); ok {
		unixListener.SetUnlinkOnClose(false)
	}
	if currentParent, err := os.Stat(parent); err != nil || !lease.parentMatches(currentParent) {
		_ = listener.Close()
		return nil, errors.New("local data socket parent changed during listener creation")
	}
	if err := unixFchmodatLocalDataSocket(lease, 0o600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	owned, err := wrapOwnedLocalDataListener(listener, socket, lease)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	releaseLease = false
	return owned, nil
}

func listenAndServeWithSignals(server *http.Server, lifecycle *proxy.Lifecycle, shutdownTimeout time.Duration, logger *slog.Logger, stopActiveGenerationTasks ...func()) error {
	return listenAndServeWithSignalsExtra(server, lifecycle, shutdownTimeout, logger, nil, stopActiveGenerationTasks...)
}

func listenAndServeWithSignalsExtra(server *http.Server, lifecycle *proxy.Lifecycle, shutdownTimeout time.Duration, logger *slog.Logger, extraErrCh <-chan error, stopActiveGenerationTasks ...func()) error {
	errCh := make(chan error, 1)
	go func() {
		err := listenAndServeHTTP(server, logger)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	sigCh := make(chan os.Signal, 2)
	watched := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if retireSignal != nil {
		watched = append(watched, retireSignal)
	}
	signal.Notify(sigCh, watched...)
	defer signal.Stop(sigCh)

	for {
		select {
		case err := <-errCh:
			return err
		case err := <-extraErrCh:
			if err != nil {
				_ = server.Close()
				return fmt.Errorf("private local data listener: %w", err)
			}
			return nil
		case sig := <-sigCh:
			if retireSignal != nil && sig == retireSignal {
				// Close idle connections after the rollout sends new traffic elsewhere.
				retireServer(server, lifecycle, logger, stopActiveGenerationTasks...)
				continue
			}
			retireServer(server, lifecycle, logger, stopActiveGenerationTasks...)
			return shutdownOnSignal(server, lifecycle, sig, shutdownTimeout, logger, errCh)
		}
	}
}

// retireServer stops connection reuse without interrupting anything in flight.
func retireServer(server *http.Server, lifecycle *proxy.Lifecycle, logger *slog.Logger, stopActiveGenerationTasks ...func()) {
	lifecycle.Retire()
	for _, stop := range stopActiveGenerationTasks {
		if stop != nil {
			stop()
		}
	}
	server.SetKeepAlivesEnabled(false)
	if logger != nil {
		logger.Info("subrouter worker retired; closing idle connections and asking clients to reconnect")
	}
}

func shutdownOnSignal(server *http.Server, lifecycle *proxy.Lifecycle, sig os.Signal, shutdownTimeout time.Duration, logger *slog.Logger, errCh chan error) error {
	if lifecycle != nil {
		lifecycle.Quiesce()
	}
	if logger != nil {
		logger.Info("subrouter shutdown signal received", "signal", sig.String(), "timeout", shutdownTimeout.String())
	}
	if shutdownTimeout < 0 {
		shutdownTimeout = 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err := server.Shutdown(ctx)
	if err == nil {
		// net/http does not wait for hijacked WebSockets. Their proxy
		// handlers remain counted until the connection actually finishes.
		err = lifecycle.WaitIdle(ctx)
	}
	if err != nil {
		if logger != nil {
			logger.Error("subrouter graceful shutdown failed", "error", err)
		}
		_ = server.Close()
		return err
	}
	return <-errCh
}

func listenAndServeHTTP(server *http.Server, logger *slog.Logger) error {
	listeners, err := inheritedSystemdListeners()
	if err != nil {
		return err
	}
	if len(listeners) == 0 {
		return server.ListenAndServe()
	}
	if logger != nil {
		logger.Info("using inherited systemd socket", "listeners", len(listeners), "addr", listeners[0].Addr().String())
	}
	return server.Serve(listeners[0])
}

func inheritedSystemdListeners() ([]net.Listener, error) {
	pid, fdCount, ok, err := systemdListenFDs(os.Getpid(), os.Getenv)
	if err != nil || !ok {
		return nil, err
	}
	unsetSystemdListenEnv()
	if pid != os.Getpid() {
		return nil, nil
	}
	listeners := make([]net.Listener, 0, fdCount)
	var errs []error
	for i := 0; i < fdCount; i++ {
		fd := uintptr(3 + i)
		file := os.NewFile(fd, fmt.Sprintf("systemd-listen-fd-%d", i))
		if file == nil {
			errs = append(errs, fmt.Errorf("fd %d is unavailable", fd))
			continue
		}
		listener, listenErr := net.FileListener(file)
		closeErr := file.Close()
		if listenErr != nil {
			errs = append(errs, fmt.Errorf("fd %d: %w", fd, listenErr))
			continue
		}
		if closeErr != nil {
			_ = listener.Close()
			errs = append(errs, fmt.Errorf("fd %d: %w", fd, closeErr))
			continue
		}
		listeners = append(listeners, listener)
	}
	if len(listeners) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return listeners, nil
}

func systemdListenFDs(currentPID int, getenv func(string) string) (int, int, bool, error) {
	rawFDs := strings.TrimSpace(getenv("LISTEN_FDS"))
	if rawFDs == "" {
		return 0, 0, false, nil
	}
	fdCount, err := strconv.Atoi(rawFDs)
	if err != nil || fdCount < 0 {
		return 0, 0, true, fmt.Errorf("invalid LISTEN_FDS %q", rawFDs)
	}
	rawPID := strings.TrimSpace(getenv("LISTEN_PID"))
	pid, err := strconv.Atoi(rawPID)
	if err != nil {
		return 0, 0, true, fmt.Errorf("invalid LISTEN_PID %q", rawPID)
	}
	if pid != currentPID {
		return pid, fdCount, true, nil
	}
	return pid, fdCount, true, nil
}

func unsetSystemdListenEnv() {
	_ = os.Unsetenv("LISTEN_PID")
	_ = os.Unsetenv("LISTEN_FDS")
	_ = os.Unsetenv("LISTEN_FDNAMES")
}

func usageScoreTTLForServe(fetchUsage bool, ttl time.Duration) time.Duration {
	if !fetchUsage {
		return 0
	}
	return ttl
}

func fetchCodexScoresWithSuccess(ctx context.Context, codexAccounts []accounts.Account) ([]selectacct.Score, int) {
	return fetchCodexScoresWithStore(ctx, accounts.DefaultCodexStore(), codexAccounts)
}

func fetchCodexScoresWithStore(ctx context.Context, store accounts.CodexStore, codexAccounts []accounts.Account) ([]selectacct.Score, int) {
	return fetchCodexScoresWithRefresh(ctx, codexAccounts, func(
		ctx context.Context, client *http.Client, account accounts.Account,
	) (accounts.Account, error) {
		stored, ok, err := store.FindStored(account.ID)
		if err != nil || !ok {
			return account, err
		}
		refreshed, _, err := store.RefreshStoredIfExpired(
			accounts.WithCodexRefreshReason(ctx, "serve.fetch-usage"), client, stored,
		)
		if err != nil {
			return account, err
		}
		if refreshedAccount, ok := refreshed.Account(refreshed.SourcePath(store)); ok {
			return refreshedAccount, nil
		}
		return account, nil
	})
}

func fetchCodexScoresWithAccountRef(ctx context.Context, ref *proxy.AccountRef, codexAccounts []accounts.Account) ([]selectacct.Score, int) {
	return fetchCodexScoresWithRefresh(ctx, codexAccounts, func(
		ctx context.Context, _ *http.Client, account accounts.Account,
	) (accounts.Account, error) {
		return ref.Refresh(accounts.WithCodexRefreshReason(ctx, "serve.fetch-usage"), account)
	})
}

func shouldStartStandaloneUsageFetch(fetchUsage bool, switchInterval time.Duration) bool {
	return fetchUsage && switchInterval <= 0
}

const codexUsageFetchConcurrency = 4

func fetchCodexScoresWithRefresh(
	ctx context.Context,
	codexAccounts []accounts.Account,
	refresh func(context.Context, *http.Client, accounts.Account) (accounts.Account, error),
) ([]selectacct.Score, int) {
	codexAccounts, _ = schedulerAccountsByProvider(codexAccounts)
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: proxy.NewOutboundTransport(),
	}
	scores := fallbackScores(codexAccounts)
	scoreByID := make(map[string]int, len(scores))
	for i, score := range scores {
		scoreByID[selectacct.ScoreKey(score.Provider, score.AccountID)] = i
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	successful := 0
	oauthAccounts := make([]accounts.Account, 0, len(codexAccounts))
	for _, account := range codexAccounts {
		if account.AuthMode == accounts.AuthModeOAuth {
			oauthAccounts = append(oauthAccounts, account)
		}
	}
	jobs := make(chan accounts.Account, len(oauthAccounts))
	for _, account := range oauthAccounts {
		jobs <- account
	}
	close(jobs)
	workers := min(codexUsageFetchConcurrency, len(oauthAccounts))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for account := range jobs {
				refreshed, err := refresh(ctx, client, account)
				if err != nil {
					slog.Warn("account refresh failed", "account", account.ID, "error", err)
					mu.Lock()
					if idx, ok := scoreByID[selectacct.ScoreKey(account.Provider, account.ID)]; ok {
						scores[idx] = selectacct.Score{AccountID: account.ID, Provider: account.Provider, Headroom: 0, ShortHeadroom: 0}
					}
					mu.Unlock()
					continue
				}
				account = refreshed
				windows, err := accounts.FetchCodexUsage(ctx, client, account)
				if err != nil {
					slog.Warn("usage fetch failed", "account", account.ID, "error", err)
					mu.Lock()
					if idx, ok := scoreByID[selectacct.ScoreKey(account.Provider, account.ID)]; ok {
						scores[idx] = selectacct.Score{AccountID: account.ID, Provider: account.Provider, Headroom: 0}
					}
					mu.Unlock()
					continue
				}
				limitWindows := make([]selectacct.LimitWindow, 0, len(windows))
				for _, window := range windows {
					limitWindows = append(limitWindows, selectacct.LimitWindow{
						Name:               window.Name,
						UsedPercent:        window.UsedPercent,
						LimitWindowSeconds: window.LimitWindowSeconds,
						ResetAfterSeconds:  window.ResetAfterSeconds,
						ResetAt:            window.ResetAt,
						Feature:            window.Feature,
					})
				}
				score := selectacct.ScoreFromLimitWindows(account.ID, 0, limitWindows)
				score.Provider = account.Provider
				mu.Lock()
				if idx, ok := scoreByID[selectacct.ScoreKey(account.Provider, account.ID)]; ok {
					scores[idx] = score
					successful++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	for _, score := range scores {
		slog.Info("account score", "account", score.AccountID, "headroom", score.Headroom)
	}
	return scores, successful
}

func fallbackScores(codexAccounts []accounts.Account) []selectacct.Score {
	scores := make([]selectacct.Score, 0, len(codexAccounts))
	for _, account := range codexAccounts {
		if account.Provider != accounts.ProviderCodex {
			continue
		}
		headroom := 1.0
		if account.AuthMode == accounts.AuthModeAPIKey {
			headroom = 0.01
		}
		scores = append(scores, selectacct.Score{AccountID: account.ID, Provider: account.Provider, Headroom: headroom, ShortHeadroom: headroom})
	}
	return scores
}

func listAccounts() error {
	codexAccounts, err := accounts.DefaultCodexStore().List()
	if err != nil {
		return err
	}
	if len(codexAccounts) == 0 {
		fmt.Println("No Codex accounts found. Run: subrouter add")
		return nil
	}
	for _, account := range codexAccounts {
		fmt.Printf("%s\t%s\t%s\n", account.ID, account.Provider, account.AuthMode)
	}
	return nil
}

func usage(program string) {
	fmt.Print(usageText(program))
}

func usageText(program string) string {
	if program == "" {
		program = "subrouter"
	}
	return fmt.Sprintf(`%[1]s routes AI coding-agent traffic across subscription accounts.

Getting started:
  %[1]s doctor             Diagnose the selected server and account access
  %[1]s version            Print build version, commit, and build date
  %[1]s update             Install the latest release (--check, --version vX.Y.Z)
  %[1]s rollback           Restore the binary replaced by the last update (--to, --list)

Credential storage:
  %[1]s storage            Show the active credential source
  %[1]s storage local      Use the workstation's account pool
  %[1]s storage legacy     Use the selected named Subrouter server

Usage:
  %[1]s                    Show usage across all configured providers
  %[1]s add                Add an account; asks whether it is Codex or Claude
  %[1]s add codex          Add a Codex account (opens OAuth login)
  %[1]s add claude         Enroll a Claude setup token
  %[1]s <provider> help    Show provider login, key and account options
  %[1]s server help        Manage server connections (alias: remote)
  %[1]s status --server NAME   Show usage without switching servers
  %[1]s add-key            Add an API key account
  %[1]s import             Import current ~/.codex/auth.json account
  %[1]s list [--ids]       List accounts; --ids adds exact identifiers
  %[1]s remove <account>   Remove from an explicitly bound local state; selected-server removal is not yet supported
  %[1]s status [--json]    Show usage across all configured providers (non-interactive)
  %[1]s errors [--since 1h] [--provider claude|codex] [--account ID] [--limit N] [--json]
                           Show recent upstream errors from the selected server
  %[1]s qwen login [--console-account <email-or-label>] <account>
                           Authorize live Qwen Token Plan quota status
  %[1]s kimi login <label> Add an isolated Kimi subscription account
  %[1]s kimi list          List Kimi CLI and managed subscription accounts
  %[1]s kimi remove <label>
                           Remove one managed Kimi subscription account
  %[1]s pick               Show the recommended account, failing if none has quota
  %[1]s reset [email]      Redeem a rate-limit reset credit (best candidate, or --all, or --dry-run)
  %[1]s usage [days]       Refresh and show API-key spend
  %[1]s trace <email>      Show OAuth refresh breadcrumbs for an account
  %[1]s codex isolation-check [--json] [--retiring-state-dir PATH] [--allow-shared-active ACCOUNT]...
                           Check serving credential isolation without changing credentials
  %[1]s codex migrate-isolation [--device-auth]
                           Re-enroll legacy Codex OAuth accounts without changing local Codex auth
  %[1]s codex enroll-isolated --retiring-state-dir PATH [--device-auth] [--only ACCOUNT]...
                           Enroll the full isolated candidate by default; repeat --only for
                           validation-only accounts (partial candidates cannot activate)

  %[1]s server list        List local and named Subrouter servers
  %[1]s server current     Show the active server
  %[1]s server health      Check reachability
  %[1]s codex login --server NAME [--device-auth]
  %[1]s codex sync --server NAME [--dry-run]

  %[1]s server             Manage named Subrouter servers
  %[1]s server status      Show server health
  %[1]s server add <name> <url> [--default]
  %[1]s server use <name|local>
  %[1]s server rename <old> <new>
  %[1]s server login <name> [--device-auth]
  %[1]s server sync <name> [--device-auth] [--yes]

  %[1]s tenant create <name> [--server <name>]     Create an isolated per-tenant account pool
  %[1]s tenant list [--server <name>]
  %[1]s tenant key create <tenant> [--server <name>]
  %[1]s tenant key revoke <tenant> <key-prefix> [--server <name>]

  %[1]s admin-keys         List stored OpenAI admin keys
  %[1]s add-admin-key      Add an sk-admin-* key
  %[1]s remove-admin-key <label>
  %[1]s attach-project <api-key-label> [--project-id <id-or-name>]

  %[1]s claude             Manage Claude accounts
  %[1]s agy                Manage Antigravity accounts
  %[1]s agy add <label> --credential-file <path>  Enroll an Antigravity OAuth account
  %[1]s agy list           List isolated Antigravity accounts
  %[1]s agy remove <label> Remove one isolated Antigravity account

  %[1]s serve [--addr 127.0.0.1:31415] [--fetch-usage=true] [--multi-tenant] [--codex-upstream URL] [--claude-upstream URL] [--kimi-upstream URL] [--zai-upstream URL] [--openrouter-upstream URL] [--deepseek-upstream URL] [--together-upstream URL] [--fireworks-upstream URL] [--opencode-zen-upstream URL] [--grok-upstream URL] [--grok-subscription-upstream URL] [--qwen-oauth-upstream URL] [--qwen-upstream URL] [--qwen-token-upstream URL] [--qwen-anthropic-upstream URL] [--antigravity-upstream URL] [--openai-compatible name=URL] [--transcripts DIR]
  %[1]s probe [--url http://127.0.0.1:31415]
  %[1]s accounts

Session stickiness:
  Prefer sending X-Subrouter-Session per conversation.
  Send X-Subrouter-Agent when the client is not Codex.
  Send X-Subrouter-User-Email for teammate-level observability.
  Send X-Subrouter-Account-ID to force a specific account, including an API-key account.
  Subrouter refreshes routing scores every 10m by default; set --sr-switch-interval=0 to disable.
  The proxy also checks common session headers, query params, and small JSON bodies.
`, program)
}

// stringList collects a repeatable string flag.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(value string) error {
	*l = append(*l, value)
	return nil
}
