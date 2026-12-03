package claude

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRenameProfileAtomicRegistryKeepsCredentialDirectory(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	dir, err := store.CreateProfile("from")
	if err != nil {
		t.Fatal(err)
	}
	credential := filepath.Join(dir, ".credentials.json")
	if err := os.WriteFile(credential, []byte(`{"claudeAiOauth":{"accessToken":"test-access","refreshToken":"test-refresh"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	profile, _ := store.FindProfile("from")
	if _, err := store.RenameProfileContext(t.Context(), "from", "to", profile.Dir, func(Profile) error { return errors.New("journal write failed") }); err == nil {
		t.Fatal("prepare failure ignored")
	}
	if _, ok := store.FindProfile("to"); ok {
		t.Fatal("prepare failure committed rename")
	}
	if _, err := store.RenameProfileContext(t.Context(), "from", "to", profile.Dir, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RenameProfileContext(t.Context(), "from", "to", profile.Dir, nil); err != nil {
		t.Fatalf("idempotent replay=%v", err)
	}
	if store.ActiveProfile() != "to" {
		t.Fatal("active profile identity was not renamed")
	}
	if _, err := os.Stat(credential); err != nil {
		t.Fatal("credential directory moved")
	}
	if _, err := store.RenameProfileContext(t.Context(), "to", "another", "different-directory", nil); !errors.Is(err, ErrProfileRenameConflict) {
		t.Fatalf("source identity changed error=%v", err)
	}
}

type renameRefreshTransport func(*http.Request) (*http.Response, error)

func (f renameRefreshTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRenameProfileWaitsForRotatingRefreshPersistence(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	if err := store.ImportProfileCredential("from", CredentialInfo{AccessToken: "old-access", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(-time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	profile, _ := store.FindProfile("from")
	started, release := make(chan struct{}), make(chan struct{})
	client := &http.Client{Transport: renameRefreshTransport(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-release
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`)), Request: r}, nil
	})}
	refreshed := make(chan error, 1)
	go func() {
		_, _, err := store.RefreshCredentialIfExpired(context.Background(), client, profile)
		refreshed <- err
	}()
	<-started
	renamed := make(chan error, 1)
	go func() {
		_, err := store.RenameProfileContext(t.Context(), "from", "to", profile.Dir, nil)
		renamed <- err
	}()
	select {
	case err := <-renamed:
		close(release)
		<-refreshed
		t.Fatalf("rename overtook active refresh: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if err := <-refreshed; err != nil {
		t.Fatal(err)
	}
	if err := <-renamed; err != nil {
		t.Fatal(err)
	}
	credential, err := store.ReadCredential(t.Context(), store.ClaudeConfigDir("to"))
	if err != nil || credential == nil || credential.RefreshToken != "new-refresh" {
		t.Fatal("rename lost the rotated credential")
	}
}
