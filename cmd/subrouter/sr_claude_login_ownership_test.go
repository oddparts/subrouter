package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/agents/claude"
)

func oauthLoginOwnershipRunner(t *testing.T) (claudeRunner, string, claude.CredentialInfo) {
	t.Helper()
	root := t.TempDir()
	store := claude.Store{Dir: root}
	original := claude.CredentialInfo{AccessToken: "working-access", RefreshToken: "working-refresh", ExpiresAt: 4102444800000}
	if _, err := store.UpsertCredentialProfile("work@example.com", original); err != nil {
		t.Fatal(err)
	}
	installSuccessfulClaudeLoginCLI(t, root, "work@example.com")
	return claudeRunner{store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}, root, original
}

func assertWorkingOAuthCredential(t *testing.T, runner claudeRunner, expected claude.CredentialInfo) {
	t.Helper()
	actual, err := runner.store.ReadCredential(t.Context(), runner.store.ClaudeConfigDir("work@example.com"))
	if err != nil || actual == nil || actual.AccessToken != expected.AccessToken || actual.RefreshToken != expected.RefreshToken {
		t.Fatalf("working credential changed or could not be read: %v", err)
	}
}

func TestClaudeOAuthWrongIdentityPreservesWorkingCredential(t *testing.T) {
	runner, root, original := oauthLoginOwnershipRunner(t)
	installSuccessfulClaudeLoginCLI(t, root, "other@example.com")
	if err := runner.addOAuth(t.Context(), "work@example.com"); err == nil || !strings.Contains(err.Error(), "expected") {
		t.Fatalf("wrong identity error = %v", err)
	}
	assertWorkingOAuthCredential(t, runner, original)
}

func TestClaudeOAuthWithoutFileOffersSetupToken(t *testing.T) {
	runner, root, original := oauthLoginOwnershipRunner(t)
	if err := os.WriteFile(filepath.Join(root, "bin", "claude"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner.authStatus = func(context.Context, string, string) (*claude.AuthStatus, error) {
		return &claude.AuthStatus{LoggedIn: true, Email: "work@example.com"}, nil
	}
	err := runner.addOAuth(t.Context(), "work@example.com")
	if err == nil || !strings.Contains(err.Error(), "sr add claude work@example.com") {
		t.Fatalf("missing-file login error did not offer setup token: %v", err)
	}
	assertWorkingOAuthCredential(t, runner, original)
}

func TestClaudeListRequiresAStoredGrant(t *testing.T) {
	runner, root, _ := oauthLoginOwnershipRunner(t)
	name := "work@example.com"
	if err := runner.store.ClearCredential(t.Context(), runner.store.ClaudeConfigDir(name)); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(root, "auth-status-called")
	cli := "#!/bin/sh\n: > " + shellQuote(record) + "\n"
	if err := os.WriteFile(filepath.Join(root, "bin", "claude"), []byte(cli), 0o755); err != nil {
		t.Fatal(err)
	}
	infos := runner.fetchInfos(t.Context())
	if len(infos) != 1 || infos[0].Auth != nil {
		t.Fatal("profile without a credential file reported Claude Code login state")
	}
	if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("list checked Claude Code authentication for an empty profile: %v", err)
	}
}

func TestClaudeOAuthStagedUploadFailurePreservesWorkingCredential(t *testing.T) {
	runner, _, original := oauthLoginOwnershipRunner(t)
	refused := errors.New("server rejected candidate")
	runner.pushStagedAfterAdd = func(_ context.Context, name string, candidate claude.CredentialInfo) (bool, error) {
		assertWorkingOAuthCredential(t, runner, original)
		if candidate.AccessToken != "claude-access" || name != "work@example.com" {
			t.Fatalf("staged upload used an unexpected grant or profile %q", name)
		}
		return false, refused
	}
	if err := runner.addOAuth(t.Context(), "work@example.com"); !errors.Is(err, refused) {
		t.Fatalf("upload error = %v", err)
	}
	assertWorkingOAuthCredential(t, runner, original)
}

func TestClaudeOAuthCancellationPreservesWorkingCredential(t *testing.T) {
	runner, _, original := oauthLoginOwnershipRunner(t)
	ctx, cancel := context.WithCancel(t.Context())
	runner.afterAuthVerified = cancel
	if err := runner.addOAuth(ctx, "work@example.com"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v", err)
	}
	assertWorkingOAuthCredential(t, runner, original)
}

func TestClaudeOAuthPublicationFailurePreservesWorkingCredential(t *testing.T) {
	runner, _, original := oauthLoginOwnershipRunner(t)
	refused := errors.New("publication lock unavailable")
	runner.mutateProfileInventoryForTest = func(context.Context, func() (bool, error)) error { return refused }
	if err := runner.addOAuth(t.Context(), "work@example.com"); !errors.Is(err, refused) {
		t.Fatalf("publication error = %v", err)
	}
	assertWorkingOAuthCredential(t, runner, original)
}

func TestClaudeOAuthIgnoresConcurrentRefreshAndPartialNativeWrites(t *testing.T) {
	runner, root, original := oauthLoginOwnershipRunner(t)
	record := filepath.Join(root, "login-directory")
	cli := "#!/bin/sh\nif [ \"$1\" = /login ]; then printf '%s' \"$CLAUDE_CONFIG_DIR\" >" + shellQuote(record) + "; exec sleep 30; fi\nexit 1\n"
	if err := os.WriteFile(filepath.Join(root, "bin", "claude"), []byte(cli), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runner.addOAuth(ctx, "work@example.com") }()
	var staged string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		body, _ := os.ReadFile(record)
		if len(body) > 0 {
			staged = string(body)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if staged == "" || staged == runner.store.ClaudeConfigDir("work@example.com") {
		t.Fatalf("login did not own a fresh profile: %q", staged)
	}
	rotated := original
	rotated.AccessToken, rotated.RefreshToken = "background-access", "background-refresh"
	if err := runner.store.WriteCredential(t.Context(), runner.store.ClaudeConfigDir("work@example.com"), rotated); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"partial-native-write"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("refresh or partial write completed login: %v", err)
	case <-time.After(2300 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled login succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled login did not stop")
	}
	assertWorkingOAuthCredential(t, runner, rotated)
}

func TestClaudeOAuthEnrollmentToAttestedLocalServer(t *testing.T) {
	for _, destination := range []string{"same store", "separate store"} {
		t.Run(destination, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", root)
			t.Setenv("SUBROUTER_STATE_DIR", root)
			const name = "work@example.test"
			installSuccessfulClaudeLoginCLI(t, root, name)
			localStore := claude.DefaultStore()
			servingStore := localStore
			if destination == "separate store" {
				servingStore = claude.Store{Dir: filepath.Join(root, "serving")}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodPost {
					var input serverAccountImportRequest
					if err := json.NewDecoder(req.Body).Decode(&input); err != nil || input.Claude == nil || input.Claude.Name != name {
						http.Error(w, "unexpected import", http.StatusBadRequest)
						return
					}
					if err := servingStore.ImportProfileCredential(name, input.Claude.Credential); err != nil {
						t.Error(err)
						http.Error(w, "import failed", http.StatusInternalServerError)
						return
					}
				}
				_, _ = io.WriteString(w, `{"ok":true}`)
			}))
			defer server.Close()
			runner := srRunner{in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
			target := srServerConfig{Name: "local", URL: server.URL, requestClient: server.Client()}
			if err := runner.addClaudeToServer(t.Context(), target, []string{"--oauth", name}); err != nil {
				t.Fatal(err)
			}
			serving, err := servingStore.ListAccounts(t.Context())
			if err != nil || len(serving) != 1 || serving[0].ID != name {
				t.Fatalf("serving grant unavailable: %v", err)
			}
			if destination == "separate store" && len(localStore.ListProfiles()) != 0 {
				t.Fatal("enrollment wrote a remote alias to the CLI store")
			}
			entries, err := os.ReadDir(localStore.InstancesDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.IsDir() && strings.HasPrefix(entry.Name(), "_p") {
					t.Fatal("enrollment left its staged grant behind")
				}
			}
		})
	}
}

func TestClaudeOAuthRemoteHandoffPublishesNoLocalRefreshChain(t *testing.T) {
	runner, _, original := oauthLoginOwnershipRunner(t)
	previousDir := runner.store.ClaudeConfigDir("work@example.com")
	settingsPath := filepath.Join(previousDir, "settings.json")
	userSettings := `{"theme":"dark"}`
	if err := os.WriteFile(settingsPath, []byte(userSettings), 0o600); err != nil {
		t.Fatal(err)
	}
	var stagedDir string
	runner.authStatus = func(_ context.Context, _ string, dir string) (*claude.AuthStatus, error) {
		if dir != previousDir {
			stagedDir = dir
		}
		return &claude.AuthStatus{LoggedIn: true, Email: "work@example.com"}, nil
	}
	runner.pushStagedAfterAdd = func(_ context.Context, _ string, candidate claude.CredentialInfo) (bool, error) {
		assertWorkingOAuthCredential(t, runner, original)
		if candidate.RefreshToken != "claude-refresh" {
			t.Fatal("upload received an unexpected staged grant")
		}
		return true, nil
	}
	if err := runner.addOAuth(t.Context(), "work@example.com"); err != nil {
		t.Fatal(err)
	}
	currentDir := runner.store.ClaudeConfigDir("work@example.com")
	credential, err := runner.store.ReadCredential(t.Context(), currentDir)
	if err != nil || credential != nil {
		t.Fatalf("remote profile retained an OAuth grant or could not be read: %v", err)
	}
	if stagedDir == "" {
		t.Fatal("test did not capture operation staging directory")
	}
	if _, err := os.Stat(stagedDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged server-owned grant remained on disk: %v", err)
	}
	if currentDir != previousDir || currentDir == stagedDir {
		t.Fatal("remote handoff moved the managed profile or used the staging directory")
	}
	profile, ok := runner.store.FindProfile("work@example.com")
	if !ok || !profile.RemoteOAuth {
		t.Fatal("local inventory did not record server ownership")
	}
	infos := runner.fetchInfos(t.Context())
	if len(infos) != 1 || !infos[0].RemoteOAuth {
		t.Fatal("the server-owned profile is missing from local status")
	}
	settings, err := os.ReadFile(settingsPath)
	if err != nil || string(settings) != userSettings {
		t.Fatalf("remote enrollment modified existing harness settings: %v", err)
	}
}

func TestClaudeOAuthRemoteAliasCanRepairWithoutNativeGrant(t *testing.T) {
	root := t.TempDir()
	installSuccessfulClaudeLoginCLI(t, root, "work@example.com")
	store := claude.Store{Dir: filepath.Join(root, "store")}
	var publishedDir string
	runner := claudeRunner{
		store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard,
		authStatus: func(_ context.Context, _ string, dir string) (*claude.AuthStatus, error) {
			if dir == publishedDir {
				t.Fatal("remote profile attempted to read a native grant")
			}
			return &claude.AuthStatus{LoggedIn: true, Email: "work@example.com"}, nil
		},
		pushStagedAfterAdd: func(_ context.Context, name string, _ claude.CredentialInfo) (bool, error) {
			if name != "work" {
				t.Fatalf("uploaded to profile %q", name)
			}
			return true, nil
		},
	}
	if err := runner.addOAuth(t.Context(), "work"); err != nil {
		t.Fatal(err)
	}
	publishedDir = store.ClaudeConfigDir("work")
	if err := runner.addOAuth(t.Context(), "work"); err != nil {
		t.Fatal(err)
	}
	if current := store.ClaudeConfigDir("work"); current != publishedDir {
		t.Fatal("remote repair moved the profile directory")
	}
	if credential, err := store.ReadCredential(t.Context(), publishedDir); err != nil || credential != nil {
		t.Fatalf("expected a credential-free proxy profile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(publishedDir, "settings.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remote enrollment wrote harness settings: %v", err)
	}
}

func TestClaudeOAuthLocalAdoptionPreservesDirectoryAndSettings(t *testing.T) {
	runner, _, _ := oauthLoginOwnershipRunner(t)
	runner.pushStagedAfterAdd = func(context.Context, string, claude.CredentialInfo) (bool, error) {
		return false, nil
	}
	previousDir := runner.store.ClaudeConfigDir("work@example.com")
	settings := []byte(`{"hooks":{"fixture":"preserve"}}`)
	if err := os.WriteFile(filepath.Join(previousDir, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runner.addOAuth(t.Context(), "work@example.com"); err != nil {
		t.Fatal(err)
	}
	currentDir := runner.store.ClaudeConfigDir("work@example.com")
	if currentDir != previousDir {
		t.Fatal("repair abandoned the existing managed profile directory")
	}
	current, err := runner.store.ReadCredential(t.Context(), currentDir)
	if err != nil || current == nil || current.RefreshToken != "claude-refresh" {
		t.Fatalf("local grant not adopted: %v", err)
	}
	actual, err := os.ReadFile(filepath.Join(currentDir, "settings.json"))
	if err != nil || string(actual) != string(settings) {
		t.Fatalf("settings changed: %s, %v", actual, err)
	}
	entries, err := os.ReadDir(runner.store.InstancesDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() != filepath.Base(currentDir) {
			t.Fatalf("repair left a native grant directory behind: %s", entry.Name())
		}
	}
}

func TestClaudeOAuthRemoteAcknowledgementSurvivesLocalFailure(t *testing.T) {
	runner, _, original := oauthLoginOwnershipRunner(t)
	previousDir := runner.store.ClaudeConfigDir("work@example.com")
	refused := errors.New("local handoff unavailable")
	runner.pushStagedAfterAdd = func(context.Context, string, claude.CredentialInfo) (bool, error) {
		return true, nil
	}
	runner.mutateProfileInventoryForTest = func(context.Context, func() (bool, error)) error { return refused }
	err := runner.addOAuth(t.Context(), "work@example.com")
	if !errors.Is(err, refused) || !strings.Contains(err.Error(), "uploaded") {
		t.Fatalf("acknowledged upload lost from error: %v", err)
	}
	assertWorkingOAuthCredential(t, runner, original)
	if runner.store.ClaudeConfigDir("work@example.com") != previousDir {
		t.Fatal("failed local handoff changed target profile")
	}
	entries, readErr := os.ReadDir(runner.store.InstancesDir())
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "_p") {
			t.Fatalf("failed handoff retained operation profile %s", entry.Name())
		}
	}
}

func TestClaudeOAuthRepairRetainsSharedResumeState(t *testing.T) {
	root := t.TempDir()
	store := claude.Store{Dir: filepath.Join(root, "store"), SharedStateDir: filepath.Join(root, "claude-home")}
	if _, err := store.CreateProfile("work@example.com"); err != nil {
		t.Fatal(err)
	}
	original := claude.CredentialInfo{AccessToken: "working-access", RefreshToken: "working-refresh", ExpiresAt: 4102444800000}
	if err := store.ImportProfileCredential("work@example.com", original); err != nil {
		t.Fatal(err)
	}
	previous := store.ClaudeConfigDir("work@example.com")
	fixtures := map[string]string{
		"projects/project/session.jsonl": "conversation transcript\n",
		"sessions/fixture.json":          "{\"session\":\"fixture\"}\n",
		"file-history/snapshot":          "prior file content\n",
		"session-env/fixture.env":        "fixture environment\n",
		"plugins/fixture/manifest.json":  "{\"fixture\":true}\n",
	}
	for relative, body := range fixtures {
		path := filepath.Join(previous, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	settings := []byte(`{"hooks":{"Stop":[{"command":"preserve fixture hook"}]}}`)
	if err := os.WriteFile(filepath.Join(previous, "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	installSuccessfulClaudeLoginCLI(t, root, "work@example.com")
	runner := claudeRunner{store: store, in: strings.NewReader(""), out: io.Discard, errOut: io.Discard}
	if err := runner.addOAuth(t.Context(), "work@example.com"); err != nil {
		t.Fatal(err)
	}
	current := store.ClaudeConfigDir("work@example.com")
	if current != previous {
		t.Fatal("repair moved the existing managed profile")
	}
	for relative, want := range fixtures {
		oldPath, newPath := filepath.Join(previous, relative), filepath.Join(current, relative)
		body, err := os.ReadFile(newPath)
		if err != nil || string(body) != want {
			t.Fatalf("resume state %s changed: %s, %v", relative, body, err)
		}
		oldInfo, err := os.Stat(oldPath)
		if err != nil {
			t.Fatal(err)
		}
		newInfo, err := os.Stat(newPath)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(oldInfo, newInfo) {
			t.Fatalf("%s no longer refers to the shared native state", relative)
		}
	}
	body, err := os.ReadFile(filepath.Join(current, "settings.json"))
	if err != nil || string(body) != string(settings) {
		t.Fatalf("profile hooks changed: %s, %v", body, err)
	}
}

func TestClaudeOAuthLegacyProfileRetainsExistingConfiguration(t *testing.T) {
	runner, _, _ := oauthLoginOwnershipRunner(t)
	previous := runner.store.ClaudeConfigDir("work@example.com")
	fixtures := []string{"projects/fixture.jsonl", "sessions/fixture.json", "session-env/fixture.env", "file-history/fixture", "plugins/fixture/manifest.json"}
	for _, relative := range fixtures {
		path := filepath.Join(previous, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(relative), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(previous, "private-unmanaged-file"), []byte("keep only in predecessor"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runner.addOAuth(t.Context(), "work@example.com"); err != nil {
		t.Fatal(err)
	}
	current := runner.store.ClaudeConfigDir("work@example.com")
	for _, relative := range fixtures {
		oldInfo, err := os.Stat(filepath.Join(previous, relative))
		if err != nil {
			t.Fatal(err)
		}
		newInfo, err := os.Stat(filepath.Join(current, relative))
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(oldInfo, newInfo) {
			t.Fatalf("legacy resume state %s changed owners", relative)
		}
	}
	if body, err := os.ReadFile(filepath.Join(current, "private-unmanaged-file")); err != nil || string(body) != "keep only in predecessor" {
		t.Fatalf("predecessor state changed: %s, %v", body, err)
	}
}
