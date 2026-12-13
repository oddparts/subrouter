package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"oddparts.dev/subrouter/internal/accounts"
)

type credentialSource string

const (
	credentialSourceLocal       credentialSource = "local"
	credentialSourceNamedServer credentialSource = "legacy"
)

type routingConfig struct {
	CredentialSource credentialSource `json:"credentialSource"`
	LocalProxyToken  string           `json:"localProxyToken,omitempty"`
}

func (c routingConfig) EffectiveCredentialSource() credentialSource {
	if c.CredentialSource == "" {
		return credentialSourceNamedServer
	}
	return c.CredentialSource
}

var errRetiredTeamRouting = errors.New("team routing was removed; run 'sr server use <name>' or 'sr server use local'")

func legacyCloudConfigPath(home string) (string, error) {
	path := strings.TrimSpace(os.Getenv("SUBROUTER_CLOUD_CONFIG"))
	if path == "" {
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return "", err
			}
		}
		path = filepath.Join(home, ".config", "subrouter", "cloud.json")
	}
	return filepath.Abs(path)
}

func routingConfigPaths(legacy string) (string, string, error) {
	if strings.TrimSpace(legacy) == "" {
		var err error
		legacy, err = legacyCloudConfigPath("")
		if err != nil {
			return "", "", err
		}
	}
	name := "routing.json"
	if filepath.Base(legacy) != "cloud.json" {
		name = filepath.Base(legacy) + ".routing.json"
	}
	return filepath.Join(filepath.Dir(legacy), name), legacy, nil
}

func loadRoutingConfig() (routingConfig, error) {
	return loadRoutingConfigAt("")
}

func loadRoutingConfigAt(legacy string) (routingConfig, error) {
	path, legacy, err := routingConfigPaths(legacy)
	if err != nil {
		return routingConfig{}, err
	}
	return loadRoutingConfigFiles(path, legacy)
}

func loadRoutingConfigFiles(path, legacy string) (routingConfig, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		var config routingConfig
		if err := json.Unmarshal(data, &config); err != nil {
			return routingConfig{}, errors.New("invalid routing settings")
		}
		if config.CredentialSource != credentialSourceLocal && config.CredentialSource != credentialSourceNamedServer {
			return routingConfig{}, errors.New("invalid routing source")
		}
		return config, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return routingConfig{}, err
	}
	data, err = os.ReadFile(legacy)
	if errors.Is(err, os.ErrNotExist) {
		return routingConfig{}, nil
	}
	if err != nil {
		return routingConfig{}, err
	}
	var previous struct {
		routingConfig
		AccessToken  json.RawMessage `json:"accessToken"`
		RefreshToken json.RawMessage `json:"refreshToken"`
		TeamID       string          `json:"teamId"`
	}
	if err := json.Unmarshal(data, &previous); err != nil {
		return routingConfig{}, errors.New("invalid legacy credential settings; move the old settings file aside to select a new route")
	}
	previous.CredentialSource = credentialSource(strings.ToLower(strings.TrimSpace(string(previous.CredentialSource))))
	switch previous.CredentialSource {
	case credentialSourceLocal, credentialSourceNamedServer:
		return previous.routingConfig, nil
	case "team", "hosted":
		return routingConfig{}, errRetiredTeamRouting
	case "":
		if strings.TrimSpace(previous.TeamID) != "" && legacyCredentialPresent(previous.AccessToken) && legacyCredentialPresent(previous.RefreshToken) {
			return routingConfig{}, errRetiredTeamRouting
		}
		return routingConfig{}, nil
	default:
		return routingConfig{}, errors.New("invalid legacy routing source")
	}
}

func legacyCredentialPresent(raw json.RawMessage) bool {
	return len(raw) != 0 && string(raw) != "null" && string(raw) != `""`
}

func routingServerProxyToken(config routingConfig) string {
	if config.EffectiveCredentialSource() == credentialSourceLocal {
		return strings.TrimSpace(config.LocalProxyToken)
	}
	return ""
}

func routingClientProxyToken(config routingConfig, targetBaseURL string) string {
	if !loopbackEndpoint(targetBaseURL) || !sameEndpoint(targetBaseURL, localBaseURL()) {
		return ""
	}
	return routingServerProxyToken(config)
}

func setRoutingSource(source credentialSource, automatic bool) error {
	path, legacy, err := routingConfigPaths("")
	if err != nil {
		return err
	}
	lock, err := lockSRServerStore(path)
	if err != nil {
		return err
	}
	defer lock.Close()
	config, err := loadRoutingConfigFiles(path, legacy)
	if err != nil && (automatic || !errors.Is(err, errRetiredTeamRouting)) {
		return err
	}
	if automatic {
		for _, name := range []string{path, legacy} {
			if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	config.CredentialSource = source
	if source == credentialSourceLocal && config.LocalProxyToken == "" {
		var secret [32]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return err
		}
		config.LocalProxyToken = base64.RawURLEncoding.EncodeToString(secret[:])
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'), 0600)
}

func (r srRunner) storage(args []string) error {
	if len(args) > 0 && args[0] == "use" {
		args = args[1:]
	}
	if len(args) > 1 {
		return errors.New("usage: sr storage [local|legacy]")
	}
	if len(args) == 1 && args[0] != "current" && args[0] != "status" {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "local", "device", "machine":
			if err := setRoutingSource(credentialSourceLocal, false); err != nil {
				return err
			}
		case "legacy", "server", "remote":
			if err := setRoutingSource(credentialSourceNamedServer, false); err != nil {
				return err
			}
		default:
			return errors.New("usage: sr storage [local|legacy]")
		}
	}
	config, err := loadRoutingConfig()
	if err != nil {
		return err
	}
	source := "named server"
	if config.EffectiveCredentialSource() == credentialSourceLocal {
		source = "local"
	}
	fmt.Fprintf(r.out, "Credential storage: %s\n", source)
	return nil
}

func (r srRunner) isolatedCodexLogin(
	ctx context.Context,
	deviceAuth bool,
) (accounts.CodexAuthFile, string, error) {
	lock, err := accounts.AcquireActiveCodexAuthLock(func() {
		fmt.Fprintln(r.out, "Another sr add/login is in progress; waiting...")
	})
	if err != nil {
		return accounts.CodexAuthFile{}, "", fmt.Errorf("lock isolated Codex login: %w", err)
	}
	defer func() { _ = lock.Close() }()

	loginHome, err := os.MkdirTemp("", "sr-codex-login-*")
	if err != nil {
		return accounts.CodexAuthFile{}, "", err
	}
	defer os.RemoveAll(loginHome)

	loginArgs := []string{"login"}
	if deviceAuth {
		loginArgs = append(loginArgs, "--device-auth")
	}
	fmt.Fprintln(r.out, "Opening isolated Codex OAuth login...")
	if err := r.commandRunner().RunWithEnv(
		ctx,
		"codex",
		loginArgs,
		[]string{"CODEX_HOME=" + loginHome},
		r.in,
		r.out,
		r.errOut,
	); err != nil {
		return accounts.CodexAuthFile{}, "", fmt.Errorf("codex login failed: %w", err)
	}
	auth, ok, err := accounts.ReadCodexAuthFile(filepath.Join(loginHome, "auth.json"))
	if err != nil {
		return accounts.CodexAuthFile{}, "", err
	}
	if !ok || auth.Tokens == nil || auth.Tokens.AccessToken == "" ||
		auth.Tokens.RefreshToken == "" || auth.Tokens.IDToken == "" {
		return accounts.CodexAuthFile{}, "", fmt.Errorf("codex login did not write complete OAuth auth")
	}
	email, err := accounts.ExtractEmailFromJWT(auth.Tokens.IDToken)
	if err != nil || strings.TrimSpace(email) == "" {
		return accounts.CodexAuthFile{}, "", fmt.Errorf("could not extract email from logged-in auth")
	}
	if err := lock.Close(); err != nil {
		return accounts.CodexAuthFile{}, "", err
	}
	return auth, email, nil
}
