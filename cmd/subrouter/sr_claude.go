package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"oddparts.dev/subrouter/internal/agents/claude"
	"oddparts.dev/subrouter/internal/proxy"
)

const srClaudeHelp = `sr claude - Manage Claude profiles

Usage:
  sr claude add <name>          Add a profile from a 1-year Claude setup token
    --setup-token               Default for sr add claude <name>
                                (runs 'claude setup-token' to mint it)
    --token TOKEN|-             Use an existing setup token or read it from stdin
    --oauth                     Use browser OAuth instead (same as 'sr claude login')
  sr claude login [name]        Add a profile with file-backed browser OAuth (defaults to the account email)
  sr claude list                List Claude accounts on the selected target
  sr claude remove <name>       Remove a local profile
  sr claude push [name]         Upload a profile to the default Subrouter server
  sr claude pick                Show the profile with the most quota left
  sr claude help                Show this help
`

var claudeSetupTokenPattern = regexp.MustCompile(`sk-ant-oat[[:alnum:]_-]{20,510}`)

type claudeRunner struct {
	store  claude.Store
	in     io.Reader
	out    io.Writer
	errOut io.Writer
	client *http.Client
	// Tests use authStatus to verify browser OAuth without a real login.
	authStatus func(context.Context, string, string) (*claude.AuthStatus, error)
	// pushToServer uploads a profile to the default Subrouter server, when
	// one is configured. nil when the claude runner is built without server
	// support (tests). pushAfterAdd is the same upload but no-ops silently
	// when no default server is configured.
	pushToServer        func(ctx context.Context, name string) error
	pushAfterAdd        func(ctx context.Context, name string) error
	pushStagedAfterAdd  func(context.Context, string, claude.CredentialInfo) (bool, error)
	attestedLocalUpload bool
	pick                func(ctx context.Context) error
	// afterAuthVerified is a test seam for cancellation and publication-failure
	// races after Claude has durably written a credential.
	afterAuthVerified func()
	// mutateProfileInventoryForTest injects failures at the publication wrapper
	// boundary, including errors returned after mutate has committed.
	mutateProfileInventoryForTest func(context.Context, func() (bool, error)) error
	// verifyToken proves a pasted setup token against Anthropic before it is
	// stored. nil selects claude.VerifyAccessToken with the runner's client.
	verifyToken func(ctx context.Context, token string) error
	// tokenIdentity reports which Claude organization a token bills against.
	// nil selects claude.VerifyAccessTokenIdentity with the runner's client,
	// unless verifyToken is stubbed, in which case no identity is probed.
	tokenIdentity func(ctx context.Context, token string) (claude.TokenIdentity, error)
	// now is the clock used to stamp a setup token's expiry. nil selects
	// time.Now.
	now func() time.Time
}

const claudeProfileReconcileTimeout = 10 * time.Second

func (r srRunner) claude(ctx context.Context, args []string) error {
	cr := claudeRunner{
		store:              claude.DefaultStore(),
		in:                 r.in,
		out:                r.out,
		errOut:             r.errOut,
		client:             r.client,
		pushToServer:       r.pushClaudeProfileToServer,
		pushAfterAdd:       r.pushClaudeProfileAfterAdd,
		pushStagedAfterAdd: r.pushStagedClaudeProfileAfterAdd,
		pick:               r.pickClaudeProfile,
	}
	return cr.run(ctx, args)
}

func (r claudeRunner) run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(r.out, srClaudeHelp)
		return nil
	}
	switch args[0] {
	case "add":
		options, err := parseClaudeAddArgs(args[1:])
		if err != nil {
			return err
		}
		if options.oauth {
			return r.addOAuth(ctx, options.name)
		}
		return r.addSetupToken(ctx, options)
	case "login":
		options, err := parseClaudeAddArgs(args[1:])
		if err != nil {
			return err
		}
		if options.token != "" || options.tokenFromStdin {
			return fmt.Errorf("sr claude login does not take --token; use 'sr add claude --token'")
		}
		return r.addOAuth(ctx, options.name)
	case "list", "ls", "status":
		if len(args) != 1 {
			return fmt.Errorf("usage: sr claude list")
		}
		return r.list(ctx, false)
	case "remove", "rm":
		if len(args) != 2 {
			return fmt.Errorf("usage: sr claude remove <name>")
		}
		return r.remove(ctx, args[1])
	case "pick":
		if r.pick == nil {
			return fmt.Errorf("pick is not available")
		}
		return r.pick(ctx)
	case "push", "upload":
		if r.pushToServer == nil {
			return fmt.Errorf("server push is not available")
		}
		name := ""
		if len(args) > 1 {
			name = args[1]
		}
		if name == "" {
			name = r.store.ActiveProfile()
		}
		if name == "" {
			return fmt.Errorf("usage: sr claude push <name>")
		}
		return r.pushToServer(ctx, name)
	case "help", "-h", "--help":
		fmt.Fprint(r.out, srClaudeHelp)
		return nil
	default:
		return fmt.Errorf("unknown command: sr claude %s\n%s", args[0], srClaudeHelp)
	}
}

type claudeAddOptions struct {
	name           string
	token          string
	tokenFromStdin bool
	oauth          bool
}

// parseClaudeAddArgs accepts `[name] [--token TOKEN|-] [--oauth|--setup-token]`
// in any order. A bare `-` after --token reads the token from stdin so scripts
// never place it on a command line.
func parseClaudeAddArgs(args []string) (claudeAddOptions, error) {
	var options claudeAddOptions
	setup := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--oauth", arg == "--login":
			options.oauth = true
		case arg == "--setup-token":
			setup = true
		case arg == "--token":
			if i+1 >= len(args) {
				return options, fmt.Errorf("usage: sr add claude <name> --token <token|->")
			}
			i++
			if err := options.setToken(args[i]); err != nil {
				return options, err
			}
		case strings.HasPrefix(arg, "--token="):
			if err := options.setToken(strings.TrimPrefix(arg, "--token=")); err != nil {
				return options, err
			}
		case strings.HasPrefix(arg, "-"):
			return options, fmt.Errorf("unknown option %q\n%s", arg, srClaudeHelp)
		default:
			if options.name != "" {
				return options, fmt.Errorf("usage: sr add claude <name> [--token <token|->] [--oauth]")
			}
			options.name = arg
		}
	}
	if setup && options.oauth {
		return options, fmt.Errorf("--setup-token and --oauth are mutually exclusive")
	}
	if options.oauth && (options.token != "" || options.tokenFromStdin) {
		return options, fmt.Errorf("--oauth and --token are mutually exclusive")
	}
	return options, nil
}

func (o *claudeAddOptions) setToken(value string) error {
	if o.token != "" || o.tokenFromStdin {
		return fmt.Errorf("--token was given twice")
	}
	if value == "-" {
		o.tokenFromStdin = true
		return nil
	}
	o.token = strings.TrimSpace(value)
	if o.token == "" {
		return fmt.Errorf("--token requires a value or - for stdin")
	}
	return nil
}

// addSetupToken is the default `sr add claude`: obtain a one-year Claude setup
// token (by running `claude setup-token`, or from --token), prove it against
// Anthropic, and store it as a refresh-less credential with its expiry
// recorded. Nothing here depends on Claude Code writing a credential file, so
// the profile directory is written by Subrouter alone.
func (r claudeRunner) addSetupToken(ctx context.Context, options claudeAddOptions) error {
	name := strings.TrimSpace(options.name)
	if name == "" {
		return fmt.Errorf("a profile name is required: use 'sr add claude <email-or-name>'")
	}
	if err := claude.ValidateProfileNameAllowEmail(name); err != nil {
		return err
	}
	token := options.token
	switch {
	case options.tokenFromStdin:
		line, err := bufio.NewReader(r.in).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		token = strings.TrimSpace(line)
	case token == "":
		minted, err := r.mintSetupToken(ctx)
		if err != nil {
			return err
		}
		token = minted
	}
	if err := claude.ValidateSetupToken(token); err != nil {
		return err
	}
	issuedAt := time.Now()
	if r.now != nil {
		issuedAt = r.now()
	}
	// One probe both proves the token and identifies the account it bills.
	// A stubbed verifyToken keeps tests off the network, so identity is then
	// probed only through an explicit tokenIdentity.
	identify := r.tokenIdentity
	if identify == nil && r.verifyToken == nil {
		identify = func(ctx context.Context, token string) (claude.TokenIdentity, error) {
			return claude.VerifyAccessTokenIdentity(ctx, r.client, token)
		}
	}
	var identity claude.TokenIdentity
	fmt.Fprintln(r.out, "Verifying the token with Anthropic...")
	var err error
	if r.verifyToken != nil {
		if err = r.verifyToken(ctx, token); err == nil && identify != nil {
			// Verification already passed; a failed identity lookup only
			// skips the duplicate-account warning.
			identity, _ = identify(ctx, token)
		}
	} else {
		identity, err = identify(ctx, token)
	}
	if err != nil {
		if errors.Is(err, claude.ErrSetupTokenRejected) {
			return fmt.Errorf("%w; mint a fresh one with 'claude setup-token' and retry", err)
		}
		return fmt.Errorf("could not verify the Claude setup token: %w", err)
	}
	if identify != nil {
		r.warnSetupTokenSharesOrganization(ctx, name, identity, identify)
	}

	credential := claude.SetupTokenCredential(token, issuedAt)
	expiresAt, _ := credential.ExpiresAtTime()

	imported := false
	if _, err := r.mutateProfileInventory(ctx, func() (bool, error) {
		err := r.store.ImportProfileCredential(name, credential)
		imported = err == nil
		return imported, err
	}); err != nil {
		if imported {
			// The credential is durably registered; a publication teardown
			// failure must not delete a profile a worker can already observe.
			return fmt.Errorf("register Claude profile committed before publication teardown failed: %w", err)
		}
		return err
	}

	fmt.Fprintf(r.out, "\nAdded Claude profile %q from a setup token.\n", name)
	fmt.Fprintf(r.out, "Expires %s. Re-run 'sr add claude %s' before then; setup tokens do not renew.\n", formatSetupTokenExpiry(expiresAt, issuedAt), name)
	if r.pushAfterAdd != nil {
		if err := r.pushAfterAdd(ctx, name); err != nil {
			fmt.Fprintf(r.errOut, "warning: server upload failed (profile stays local-only): %v\n", err)
			fmt.Fprintf(r.errOut, "Retry with: sr claude push %s\n", name)
		}
	}
	return nil
}

// setupTokenIdentityCheckTimeout bounds the comparison against already stored
// profiles; it is advisory and must not hold up an add.
const setupTokenIdentityCheckTimeout = 20 * time.Second

// setupTokenIdentityCheckConcurrency caps how many stored profiles are probed
// at once.
const setupTokenIdentityCheckConcurrency = 4

// warnSetupTokenSharesOrganization warns when the token being added bills the
// same Claude organization as a different stored profile. `claude setup-token`
// mints for whichever account the browser is signed in to, so a token saved
// under another account's name stores one account twice and leaves the named
// account out of the pool. Two seats of one team plan also share an
// organization, so this is a warning and never a refusal.
func (r claudeRunner) warnSetupTokenSharesOrganization(
	ctx context.Context,
	name string,
	identity claude.TokenIdentity,
	identify func(context.Context, string) (claude.TokenIdentity, error),
) {
	if identity.OrganizationID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, setupTokenIdentityCheckTimeout)
	defer cancel()
	profiles := r.store.ListProfiles()
	others := make([]claude.TokenIdentity, len(profiles))
	// Each comparison is a real request on another account, so a large store
	// must not turn one add into a burst.
	slots := make(chan struct{}, setupTokenIdentityCheckConcurrency)
	var wg sync.WaitGroup
	for i, profile := range profiles {
		if profile.Name == name {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				return
			}
			credential, err := r.store.ReadCredential(ctx, r.store.PreferredInstancePath(r.store.InstancePath(profile.Name)))
			if err != nil || credential == nil || credential.AccessToken == "" {
				return
			}
			// An unreadable or rejected stored token is that profile's own
			// problem; it gives no evidence about this add.
			others[i], _ = identify(ctx, credential.AccessToken)
		}()
	}
	wg.Wait()
	for i, other := range others {
		if other.OrganizationID != identity.OrganizationID {
			continue
		}
		evidence := ""
		if !identity.WeeklyResetAt.IsZero() && identity.WeeklyResetAt.Equal(other.WeeklyResetAt) {
			evidence = " and reports the same weekly limit window"
		}
		fmt.Fprintf(r.errOut, "warning: this token belongs to the same Claude organization as profile %q%s.\n", profiles[i].Name, evidence)
		fmt.Fprintf(r.errOut, "Unless both are seats of one team plan, the browser was signed in to that account when the token was minted, and %q now duplicates it.\n", name)
		fmt.Fprintf(r.errOut, "To fix: sign in to claude.ai as %s only, then re-run 'sr add claude %s'.\n", name, name)
	}
}

// mintSetupToken runs `claude setup-token` attached to the user's terminal and
// captures the token Claude prints. The prompt remains as a fallback for CLI
// versions that do not print a machine-detectable token.
func (r claudeRunner) mintSetupToken(ctx context.Context) (string, error) {
	claudePath, ok := claude.DetectCLI()
	if !ok {
		return "", fmt.Errorf("Claude CLI not found. Install from https://claude.ai/download, or pass --token <token> from a machine that has it")
	}
	// A scratch config dir keeps the mint away from the user's own Claude
	// login and skips the first-run wizard; setup-token itself writes nothing.
	scratchDir, err := os.MkdirTemp("", "sr-claude-setup-token-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(scratchDir)
	if err := prepareClaudeLoginFastPath(scratchDir); err != nil {
		fmt.Fprintf(r.errOut, "Warning: could not pre-seed the Claude scratch config: %s\n", err)
	}
	fmt.Fprintln(r.out, "Starting 'claude setup-token'...")
	fmt.Fprintln(r.out, "Complete the browser login. Claude prints a token valid for one year; paste it at the prompt that follows.")
	fmt.Fprintln(r.out)
	cmd := exec.CommandContext(ctx, claudePath, "setup-token")
	cmd.Dir = scratchDir
	cmd.Stdin = r.in
	var transcript bytes.Buffer
	cmd.Stdout = io.MultiWriter(r.out, &transcript)
	cmd.Stderr = io.MultiWriter(r.errOut, &transcript)
	cmd.Env = claude.EnvForConfigDir(scratchDir)
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("claude setup-token did not complete: %w", err)
	}
	r.restoreTerminal()
	if token := claudeSetupTokenPattern.FindString(transcript.String()); token != "" {
		return token, nil
	}
	fmt.Fprintln(r.out)
	reader := bufio.NewReader(r.in)
	token, err := promptSecret(r.out, reader, r.in, "Paste the token printed above (sk-ant-oat01-...): ")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(token), nil
}

// formatSetupTokenExpiry renders "2027-09-02 (in 365 days)". Days are rounded
// so a token minted seconds ago reads as one year, not 364 days.
func formatSetupTokenExpiry(expiresAt, now time.Time) string {
	days := int(math.Round(expiresAt.Sub(now).Hours() / 24))
	switch {
	case days < 0:
		return expiresAt.UTC().Format("2006-01-02") + " (expired)"
	case days == 0:
		return expiresAt.UTC().Format("2006-01-02") + " (today)"
	case days == 1:
		return expiresAt.UTC().Format("2006-01-02") + " (in 1 day)"
	default:
		return fmt.Sprintf("%s (in %d days)", expiresAt.UTC().Format("2006-01-02"), days)
	}
}

func readClaudeOAuthEmail(instancePath string) string {
	body, err := os.ReadFile(filepath.Join(instancePath, ".claude.json"))
	if err != nil {
		return ""
	}
	var state struct {
		OAuthAccount struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"oauthAccount"`
	}
	if err := json.Unmarshal(body, &state); err != nil {
		return ""
	}
	email := strings.TrimSpace(state.OAuthAccount.EmailAddress)
	if !strings.Contains(email, "@") {
		return ""
	}
	return email
}

func (r claudeRunner) addOAuth(ctx context.Context, name string) (returnErr error) {
	if r.pushStagedAfterAdd == nil && r.pushAfterAdd != nil {
		return fmt.Errorf("Claude OAuth upload requires staged credential ownership")
	}
	claudePath, ok := claude.DetectCLI()
	if !ok {
		return fmt.Errorf("Claude CLI not found. Install from https://claude.ai/download")
	}
	if name != "" {
		if err := claude.ValidateProfileNameAllowEmail(name); err != nil {
			return err
		}
		for _, profile := range r.store.ListProfiles() {
			if strings.EqualFold(profile.Name, name) {
				name = profile.Name
				break
			}
		}
	}
	statusForPath := r.authStatus
	if statusForPath == nil {
		statusForPath = claude.AuthStatusForPath
	}
	profile, exists := r.store.FindProfile(name)
	expectedEmail := profile.OAuthEmail
	if strings.Contains(name, "@") {
		expectedEmail = name
	}
	if exists && expectedEmail == "" {
		instancePath := r.store.PreferredInstancePath(r.store.InstancePath(name))
		expectedEmail = readClaudeOAuthEmail(instancePath)
		if expectedEmail == "" {
			previous, err := statusForPath(ctx, claudePath, r.store.ClaudeConfigDir(name))
			if err != nil {
				return err
			}
			if previous == nil || !previous.LoggedIn || previous.Email == "" {
				return fmt.Errorf("cannot verify the existing Claude account identity; use an email-named profile")
			}
			expectedEmail = previous.Email
		}
	}
	// Routine refreshes cannot write to this browser operation's directory.
	instancePath, tempDir, err := r.store.CreateTempInstance()
	if err != nil {
		return err
	}
	configDir := instancePath
	registered := false
	defer func() {
		if tempDir != "" && !registered && !r.profileInventoryReferencesDir(tempDir) {
			returnErr = errors.Join(returnErr, r.cleanupTemporaryInstance(ctx, tempDir))
		}
	}()
	if err := prepareClaudeLoginFastPath(configDir); err != nil {
		return err
	}
	fmt.Fprintln(r.out, "Starting Claude Code...")
	fmt.Fprintln(r.out, "Complete the OAuth login in your browser. Claude closes automatically when it writes the credential file.")
	if runtime.GOOS == "darwin" {
		fmt.Fprintln(r.out, "If Claude stays open after login, exit it. For setup-token enrollment, run 'sr add claude <name>'.")
	}
	cmd := exec.CommandContext(ctx, claudePath, "/login")
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = configDir, r.in, r.out, r.errOut
	cmd.Env = claude.EnvForConfigDir(configDir)
	exitErr, autoClosed := r.runClaudeUntilCredential(ctx, cmd, configDir)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if exitErr != nil && !autoClosed {
		return fmt.Errorf("Claude login did not complete: %w", exitErr)
	}
	status, err := statusForPath(ctx, claudePath, configDir)
	if err != nil || status == nil || !status.LoggedIn {
		return errors.Join(fmt.Errorf("login was not completed with a verified account identity"), err)
	}
	email := strings.TrimSpace(status.Email)
	if !strings.Contains(email, "@") || claude.ValidateProfileNameAllowEmail(email) != nil {
		return fmt.Errorf("Claude login did not report a valid account email")
	}
	if expectedEmail != "" && !strings.EqualFold(email, strings.TrimSpace(expectedEmail)) {
		return fmt.Errorf("Claude login used %q, expected %q", email, expectedEmail)
	}
	credential, err := r.store.ReadCredential(ctx, configDir)
	if err != nil || credential == nil || strings.TrimSpace(credential.AccessToken) == "" || strings.TrimSpace(credential.RefreshToken) == "" {
		if name == "" {
			name = email
		}
		return errors.Join(fmt.Errorf("Claude OAuth login did not write a complete credential file. For setup-token enrollment, run 'sr add claude %s'", name), err)
	}
	if name == "" {
		name = email
		for _, candidate := range r.store.ListProfiles() {
			if strings.EqualFold(candidate.Name, name) {
				name = candidate.Name
				profile, exists = candidate, true
				break
			}
		}
	}
	if err := claude.ValidateProfileNameAllowEmail(name); err != nil {
		return err
	}
	if r.afterAuthVerified != nil {
		r.afterAuthVerified()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	targetConfigDir := r.store.PreferredInstancePath(r.store.InstancePath(name))
	uploaded := false
	var previousFile os.FileInfo
	if r.pushStagedAfterAdd != nil {
		if exists && !r.attestedLocalUpload {
			previousFile, err = r.store.CredentialFileInfo(targetConfigDir)
			if err != nil {
				return err
			}
		}
		uploaded, err = r.pushStagedAfterAdd(ctx, name, *credential)
		if err != nil {
			return fmt.Errorf("upload staged Claude credential: %w", err)
		}
	}
	if uploaded {
		// The server owns the grant after acknowledging the upload.
		if err := r.cleanupTemporaryInstance(ctx, tempDir); err != nil {
			return fmt.Errorf("Claude credential uploaded; remove staged grant: %w", err)
		}
		tempDir = ""
		if r.attestedLocalUpload {
			fmt.Fprintf(r.out, "\nAdded Claude profile %q (%s).\n", name, email)
			return nil
		}
	}
	if uploaded && !exists {
		_, tempDir, err = r.store.CreateTempInstance()
		if err != nil {
			return fmt.Errorf("Claude credential uploaded; create local profile record: %w", err)
		}
	}
	publicationCtx := ctx
	if uploaded {
		var cancel context.CancelFunc
		publicationCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), claudeProfileReconcileTimeout)
		defer cancel()
	}
	committed, publishErr := r.mutateProfileInventory(publicationCtx, func() (bool, error) {
		current, found := r.store.FindProfile(name)
		if found != exists || (found && (current.Dir != profile.Dir || current.CreatedAt != profile.CreatedAt || current.OAuthEmail != profile.OAuthEmail || current.RemoteOAuth != profile.RemoteOAuth)) {
			return false, fmt.Errorf("Claude profile %q changed during login", name)
		}
		if !uploaded && exists {
			previous, err := r.store.ReadCredential(ctx, targetConfigDir)
			if err != nil {
				return false, err
			}
			if previous == nil {
				err = r.store.ImportProfileCredential(name, *credential)
			} else {
				err = r.store.WriteCredential(ctx, targetConfigDir, *credential)
			}
			if err != nil {
				return false, err
			}
		}
		dir := tempDir
		if exists {
			dir = filepath.Base(r.store.InstancePath(name))
		}
		if uploaded {
			configToClear := ""
			if exists {
				if err := checkClaudeCredentialFile(r.store, targetConfigDir, previousFile); err != nil {
					return false, err
				}
				configToClear = targetConfigDir
			}
			var err error
			registered, err = publishRemoteClaudeProfile(publicationCtx, r.store, name, dir, email, configToClear)
			return registered, err
		}
		err := r.store.RegisterOAuthProfile(name, dir, email, false)
		if !exists {
			registered = err == nil || errors.Is(err, claude.ErrProfileRegistryWriteCommitted)
		}
		return exists || registered, err
	})
	if publishErr != nil {
		if uploaded {
			return fmt.Errorf("Claude credential uploaded; local profile publication failed: %w", publishErr)
		}
		if committed {
			return fmt.Errorf("Claude profile published before transaction teardown failed: %w", publishErr)
		}
		return fmt.Errorf("publish Claude profile: %w", publishErr)
	}
	fmt.Fprintf(r.out, "\nAdded Claude profile %q (%s).\n", name, email)
	return nil
}

// prepareClaudeLoginFastPath seeds a fresh profile's config dir so Claude
// Code boots straight into the browser OAuth flow instead of walking the
// first-run wizard: onboarding is marked complete (skips the theme picker
// and tour) and the login method is pinned to the Claude-account flow
// (skips the claude.ai-vs-Console picker). Existing values are preserved,
// so re-running add against a lived-in profile changes nothing.
func prepareClaudeLoginFastPath(configDir string) error {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}
	statePath := filepath.Join(configDir, ".claude.json")
	state := map[string]any{}
	if body, err := os.ReadFile(statePath); err == nil {
		if err := json.Unmarshal(body, &state); err != nil {
			return fmt.Errorf("parse %s: %w", statePath, err)
		}
	}
	if onboarded, _ := state["hasCompletedOnboarding"].(bool); !onboarded {
		state["hasCompletedOnboarding"] = true
		out, err := json.MarshalIndent(state, "", "  ")
		if err != nil {
			return err
		}
		out = append(out, '\n')
		if err := os.WriteFile(statePath, out, 0o600); err != nil {
			return err
		}
	}
	settingsPath := filepath.Join(configDir, "settings.json")
	settings := map[string]any{}
	if body, err := os.ReadFile(settingsPath); err == nil {
		if err := json.Unmarshal(body, &settings); err != nil {
			return fmt.Errorf("parse %s: %w", settingsPath, err)
		}
	}
	if _, ok := settings["forceLoginMethod"]; ok {
		return nil
	}
	settings["forceLoginMethod"] = "claudeai"
	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return os.WriteFile(settingsPath, out, 0o600)
}

func (r claudeRunner) list(ctx context.Context, numbered bool) error {
	infos := r.fetchInfos(ctx)
	displayClaudeProfiles(r.out, infos, numbered)
	return nil
}

func (r claudeRunner) fetchInfos(ctx context.Context) []claude.ProfileInfo {
	profiles := r.store.ListProfiles()
	active := r.store.ActiveProfile()
	claudePath, _ := claude.DetectCLI()
	infos := make([]claude.ProfileInfo, len(profiles))
	var wg sync.WaitGroup
	for i, profile := range profiles {
		i, profile := i, profile
		infos[i] = claude.ProfileInfo{Name: profile.Name, Active: profile.Name == active, CreatedAt: profile.CreatedAt, RemoteOAuth: profile.RemoteOAuth}
		if profile.RemoteOAuth {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			claudeConfigDir := r.store.ClaudeConfigDir(profile.Name)
			credential, err := r.store.ReadCredential(ctx, claudeConfigDir)
			if err != nil {
				infos[i].Error = err
				return
			}
			infos[i].Credential = credential
			if credential == nil || credential.AccessToken == "" || credential.LongLived() {
				return
			}
			auth, err := claude.AuthStatusForPath(ctx, claudePath, claudeConfigDir)
			if err != nil {
				infos[i].Error = err
				return
			}
			infos[i].Auth = auth
			usage, err := claude.FetchUsage(ctx, r.client, credential.AccessToken)
			if err == nil {
				infos[i].Usage = usage
			}
		}()
	}
	wg.Wait()
	return infos
}

func (r claudeRunner) remove(ctx context.Context, selector string) error {
	profile, ok, err := r.store.MatchProfile(selector)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("profile %q not found", selector)
	}
	if err := r.removeProfileInventory(ctx, profile.Name); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Removed Claude profile: %s\n", profile.Name)
	return nil
}

func (r claudeRunner) mutateProfileInventory(ctx context.Context, mutate func() (bool, error)) (committed bool, err error) {
	trackedMutate := func() (bool, error) {
		committed, err = mutate()
		return committed, err
	}
	if r.mutateProfileInventoryForTest != nil {
		err = r.mutateProfileInventoryForTest(ctx, trackedMutate)
		return committed, err
	}
	err = proxy.PublishAccountDiskMutation(ctx, r.store.Dir, trackedMutate)
	return committed, err
}

func (r claudeRunner) removeProfileInventory(ctx context.Context, name string) error {
	_, err := r.mutateProfileInventory(ctx, func() (bool, error) {
		removed, err := r.store.RemoveProfile(name)
		if err != nil {
			return removed, err
		}
		if !removed {
			return false, fmt.Errorf("profile %q not found", name)
		}
		return true, nil
	})
	return err
}

func (r claudeRunner) cleanupTemporaryInstance(ctx context.Context, dir string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claudeProfileReconcileTimeout)
	defer cancel()
	return r.store.CleanupInstanceContext(cleanupCtx, dir)
}

func (r claudeRunner) profileInventoryReferencesDir(dir string) bool {
	for _, profile := range r.store.ListProfiles() {
		if profile.Dir == dir {
			return true
		}
	}
	return false
}

// runClaudeUntilCredential runs the interactive Claude login and polls for the
// OAuth credential landing in the profile's config dir. As soon as it appears,
// the Claude process is closed automatically so the user does not have to exit
// by hand. Returns the process exit error and whether we initiated the close
// (in which case a non-nil exit error is expected and not a failure).
func (r claudeRunner) runClaudeUntilCredential(ctx context.Context, cmd *exec.Cmd, claudeConfigDir string) (error, bool) {
	before, err := r.store.ReadCredential(ctx, claudeConfigDir)
	if err != nil {
		return fmt.Errorf("read Claude credential before login: %w", err), false
	}
	if before != nil && (before.AccessToken != "" || before.RefreshToken != "") {
		return fmt.Errorf("Claude browser login requires an empty profile"), false
	}
	if err := cmd.Start(); err != nil {
		return err, false
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err, false
		case <-ctx.Done():
			err := closeInteractiveProcess(cmd, done)
			return err, true
		case <-ticker.C:
			credential, _ := r.store.ReadCredential(ctx, claudeConfigDir)
			if credential == nil || credential.AccessToken == "" || credential.RefreshToken == "" {
				continue
			}
			fmt.Fprintln(r.errOut, "\nLogin detected; closing Claude...")
			err := closeInteractiveProcess(cmd, done)
			r.restoreTerminal()
			return err, true
		}
	}
}

// closeInteractiveProcess ends an interactive TUI process: SIGINT twice (Claude
// requires a double Ctrl-C), then SIGTERM, then SIGKILL, waiting briefly after
// each signal.
func closeInteractiveProcess(cmd *exec.Cmd, done <-chan error) error {
	if cmd.Process == nil {
		return <-done
	}
	for i := 0; i < 2; i++ {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case err := <-done:
			return err
		case <-time.After(750 * time.Millisecond):
		}
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
	}
	_ = cmd.Process.Kill()
	return <-done
}

// restoreTerminal best-effort resets the controlling terminal in case the
// closed TUI left it in raw mode.
func (r claudeRunner) restoreTerminal() {
	stdin, ok := r.in.(*os.File)
	if !ok {
		return
	}
	cmd := exec.Command("stty", "sane")
	cmd.Stdin = stdin
	_ = cmd.Run()
}

type claudeRow struct {
	label    string
	used     float64
	resetsIn string
}

func displayClaudeProfiles(out io.Writer, infos []claude.ProfileInfo, numbered bool) {
	if len(infos) == 0 {
		fmt.Fprintln(out, "No Claude profiles. Run 'sr add claude' to create one.")
		return
	}
	colored := colorEnabled(out)
	width := 0
	for _, info := range infos {
		for _, row := range collectClaudeRows(info) {
			width = max(width, len(row.label))
		}
	}
	fmt.Fprintln(out)
	for i, info := range infos {
		prefix := ""
		if numbered {
			prefix = fmt.Sprintf("%d) ", i+1)
		}
		active := ""
		if info.Active {
			active = " " + style(colored, ansiCyan, "(active)")
		}
		if info.Error != nil {
			fmt.Fprintf(out, "%s%s%s\n", style(colored, ansiDim, prefix), style(colored, ansiBold+ansiWhite, info.Name), active)
			fmt.Fprintf(out, "  %s\n\n", style(colored, ansiRed, "Error: "+info.Error.Error()))
			continue
		}
		if info.RemoteOAuth {
			fmt.Fprintf(out, "%s%s%s\n  Managed by the server\n\n", style(colored, ansiDim, prefix), style(colored, ansiBold+ansiWhite, info.Name), active)
			continue
		}
		tokenLine := setupTokenStatusLine(info, colored, time.Now())
		if info.Auth == nil || !info.Auth.LoggedIn {
			fmt.Fprintf(out, "%s%s%s\n", style(colored, ansiDim, prefix), style(colored, ansiBold+ansiWhite, info.Name), active)
			if tokenLine != "" {
				// A setup-token profile needs no Claude Code login state; the
				// stored credential and its expiry are the whole story.
				fmt.Fprintln(out, "  "+tokenLine)
			} else {
				fmt.Fprintln(out, "  "+style(colored, ansiDim, "not logged in"))
			}
			fmt.Fprintln(out)
			continue
		}
		plan := ""
		if info.Auth.SubscriptionType != "" {
			plan = " " + style(colored, ansiDim, "["+info.Auth.SubscriptionType+"]")
		}
		fmt.Fprintf(out, "%s%s%s%s\n", style(colored, ansiDim, prefix), style(colored, ansiBold+ansiWhite, info.Name), plan, active)
		if tokenLine != "" {
			fmt.Fprintln(out, "  "+tokenLine)
		}
		rows := collectClaudeRows(info)
		if len(rows) == 0 && tokenLine != "" {
			// A setup token has no profile scope, so the usage endpoint and the
			// email lookup have nothing to add beyond the token line.
			fmt.Fprintln(out)
			continue
		}
		if len(rows) == 0 {
			detail := info.Auth.Email
			if detail == "" {
				detail = "unknown"
			}
			if info.Auth.OrgName != "" {
				detail += " (" + info.Auth.OrgName + ")"
			}
			fmt.Fprintf(out, "  %s\n\n", style(colored, ansiDim, detail))
			continue
		}
		for _, row := range rows {
			fmt.Fprintf(out, "  %s: %s %s", style(colored, ansiDim, pad(row.label, width)), renderBar(row.used, colored), style(colored, usageColor(row.used), formatPercentLeft(row.used)+" left"))
			if row.resetsIn != "" {
				fmt.Fprintf(out, " %s", style(colored, ansiDim, "resets in "+row.resetsIn))
			}
			fmt.Fprintln(out)
		}
		fmt.Fprintln(out)
	}
}

// setupTokenStatusLine describes a long-lived (setup token) credential and
// when it stops working. It returns "" for refreshable OAuth profiles.
func setupTokenStatusLine(info claude.ProfileInfo, colored bool, now time.Time) string {
	if !info.Credential.LongLived() {
		return ""
	}
	expiresAt, ok := info.Credential.ExpiresAtTime()
	if !ok {
		return style(colored, ansiDim, "setup token, expiry unknown")
	}
	remaining := expiresAt.Sub(now)
	switch {
	case remaining <= 0:
		return style(colored, ansiRed, "setup token expired "+expiresAt.UTC().Format("2006-01-02")+" (re-add with: sr add claude "+info.Name+")")
	case remaining <= claude.SetupTokenExpiryWarning:
		return style(colored, ansiYellow, "setup token expires "+formatSetupTokenExpiry(expiresAt, now)+" (re-add with: sr add claude "+info.Name+")")
	default:
		return style(colored, ansiDim, "setup token, expires "+formatSetupTokenExpiry(expiresAt, now))
	}
}

func collectClaudeRows(info claude.ProfileInfo) []claudeRow {
	if info.Usage == nil {
		return nil
	}
	var rows []claudeRow
	add := func(label string, limit *claude.RateLimit) {
		if limit == nil || limit.Utilization == nil {
			return
		}
		rows = append(rows, claudeRow{label: label, used: *limit.Utilization, resetsIn: formatResetTime(limit.ResetsAt)})
	}
	add("5h limit", info.Usage.FiveHour)
	add("7d limit", info.Usage.SevenDay)
	add("Opus (weekly)", info.Usage.SevenDayOpus)
	add("Sonnet (weekly)", info.Usage.SevenDaySonnet)
	if info.Usage.ExtraUsage != nil && info.Usage.ExtraUsage.IsEnabled && info.Usage.ExtraUsage.Utilization != nil {
		rows = append(rows, claudeRow{label: "Extra usage", used: *info.Usage.ExtraUsage.Utilization})
	}
	return rows
}

func formatResetTime(value string) string {
	if value == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return ""
	}
	seconds := int64(time.Until(t).Seconds())
	if seconds < 0 {
		seconds = 0
	}
	return formatDuration(seconds)
}
