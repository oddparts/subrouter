package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"oddparts.dev/subrouter/internal/agents/claude"
)

func (r srRunner) pushClaudeProfileToServer(ctx context.Context, name string) error {
	return r.pushClaudeProfile(ctx, name, true)
}

// addClaudeToServer retains the selected target throughout enrollment and upload.
func (r srRunner) addClaudeToServer(ctx context.Context, server srServerConfig, args []string) error {
	store := claude.DefaultStore()
	cr := claudeRunner{
		store: store, in: r.in, out: r.out, errOut: r.errOut, client: r.client,
		attestedLocalUpload: server.requestClient != nil,
		pushStagedAfterAdd: func(ctx context.Context, name string, credential claude.CredentialInfo) (bool, error) {
			return r.uploadStagedClaudeToServer(ctx, server, name, credential)
		},
		pushAfterAdd: func(ctx context.Context, name string) error {
			profile, ok, err := store.MatchProfile(name)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("Claude profile was not created")
			}
			credential, err := store.ReadCredential(ctx, store.ClaudeConfigDir(profile.Name))
			if err != nil {
				return err
			}
			if credential == nil {
				return fmt.Errorf("Claude credential was not created")
			}
			return r.uploadServerClaudeAccount(ctx, server, profile.Name, *credential)
		},
	}
	return cr.run(ctx, append([]string{"add"}, args...))
}

// pushClaudeProfileAfterAdd is the auto-upload hook for 'sr add claude': a
// missing default server is a silent no-op (purely local setups stay local).
func (r srRunner) pushClaudeProfileAfterAdd(ctx context.Context, name string) error {
	return r.pushClaudeProfile(ctx, name, false)
}

func (r srRunner) pushStagedClaudeProfileAfterAdd(ctx context.Context, name string, credential claude.CredentialInfo) (bool, error) {
	server, ok, err := r.claudeUploadServer(false)
	if err != nil || !ok {
		return false, err
	}
	return r.uploadStagedClaudeToServer(ctx, server, name, credential)
}

func (r srRunner) uploadStagedClaudeToServer(ctx context.Context, server srServerConfig, name string, credential claude.CredentialInfo) (bool, error) {
	if err := requireManagedClaudeServerIdentity(server); err != nil {
		return false, err
	}
	err := r.uploadServerClaudeAccount(ctx, server, name, credential)
	return err == nil, err
}

func (r srRunner) claudeUploadServer(requireServer bool) (srServerConfig, bool, error) {
	config, err := loadRoutingConfig()
	if err != nil {
		return srServerConfig{}, false, err
	}
	switch source := config.EffectiveCredentialSource(); source {
	case credentialSourceLocal:
		if requireServer {
			return srServerConfig{}, false, fmt.Errorf("credential storage is local; the profile already stays on this machine")
		}
		return srServerConfig{}, false, nil
	}
	server, ok, err := r.defaultRemoteServer()
	if err != nil {
		return srServerConfig{}, false, err
	}
	if !ok && requireServer {
		return srServerConfig{}, false, fmt.Errorf("no default Subrouter server configured; run '%s server use <name>'", r.programOrSubrouter())
	}
	return server, ok, nil
}

func (r srRunner) pushClaudeProfile(ctx context.Context, name string, requireServer bool) error {
	server, ok, err := r.claudeUploadServer(requireServer)
	if err != nil || !ok {
		return err
	}
	if err := requireManagedClaudeServerIdentity(server); err != nil {
		return err
	}
	store := claude.DefaultStore()
	profile, ok, err := store.MatchProfile(name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("Claude profile %q not found", name)
	}
	if profile.RemoteOAuth {
		return fmt.Errorf("Claude profile %q is already managed by a server", profile.Name)
	}
	configDir := store.ClaudeConfigDir(profile.Name)
	credential, err := store.ReadCredential(ctx, configDir)
	if err != nil {
		return err
	}
	if credential == nil || credential.AccessToken == "" {
		return fmt.Errorf("Claude profile %q has no credential to upload", profile.Name)
	}
	var previousFile os.FileInfo
	if credential.RefreshToken != "" {
		previousFile, err = store.CredentialFileInfo(configDir)
		if err != nil {
			return err
		}
	}
	if err := r.uploadServerClaudeAccount(ctx, server, profile.Name, *credential); err != nil {
		r.printUploadOutcome(false, fmt.Sprintf("Upload of Claude profile %s to server %s failed.", profile.Name, server.Name))
		return err
	}
	if credential.RefreshToken != "" {
		transferCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claudeProfileReconcileTimeout)
		defer cancel()
		cr := claudeRunner{store: store}
		_, err = cr.mutateProfileInventory(transferCtx, func() (bool, error) {
			current, ok := store.FindProfile(profile.Name)
			if !ok || current != profile {
				return false, fmt.Errorf("Claude profile %q changed during upload", profile.Name)
			}
			local, err := store.ReadCredential(transferCtx, configDir)
			if err != nil {
				return false, err
			}
			if local == nil || local.AccessToken != credential.AccessToken || local.RefreshToken != credential.RefreshToken {
				return false, fmt.Errorf("Claude credential for %q changed during upload", profile.Name)
			}
			if err := checkClaudeCredentialFile(store, configDir, previousFile); err != nil {
				return false, err
			}
			dir := filepath.Base(store.InstancePath(profile.Name))
			return publishRemoteClaudeProfile(transferCtx, store, profile.Name, dir, profile.OAuthEmail, configDir)
		})
		if err != nil {
			return fmt.Errorf("Claude credential uploaded; local ownership update failed: %w", err)
		}
	}
	r.printUploadOutcome(true, fmt.Sprintf("Uploaded Claude profile %s to server %s.", profile.Name, server.Name))
	return nil
}

func checkClaudeCredentialFile(store claude.Store, configDir string, before os.FileInfo) error {
	current, err := store.CredentialFileInfo(configDir)
	if err != nil {
		return err
	}
	// Uploads to a daemon sharing this store replace even an identical grant.
	if (before != nil || current != nil) && !os.SameFile(before, current) {
		return fmt.Errorf("local Claude credential file changed during upload")
	}
	return nil
}

func publishRemoteClaudeProfile(ctx context.Context, store claude.Store, name, dir, email, configDir string) (bool, error) {
	// Record server ownership first so a failed deletion cannot make the grant routable locally.
	err := store.RegisterOAuthProfile(name, dir, email, true)
	if err != nil && !errors.Is(err, claude.ErrProfileRegistryWriteCommitted) {
		return false, err
	}
	if configDir != "" {
		err = errors.Join(err, store.ClearCredential(ctx, configDir))
	}
	return true, err
}

func requireManagedClaudeServerIdentity(server srServerConfig) error {
	parsed, _ := url.Parse(canonicalServerProxyRootURL(server))
	if parsed != nil && strings.EqualFold(parsed.Scheme, "http") && !isLoopbackServerHost(parsed.Hostname()) && strings.TrimSpace(server.TailscaleNodeID) == "" {
		return fmt.Errorf("plaintext remote Claude server %q has no exact Tailscale node identity; re-add the server before uploading credentials", server.Name)
	}
	return nil
}
