package proxy

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestV2IdentitiesInMemory(t *testing.T) {
	ids := newV2Identities("")
	a := accounts.Account{ID: "user@example.test", Provider: accounts.ProviderCodex}
	first, err := ids.id(a)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ids.id(a)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("same account IDs differ: %q != %q", first, second)
	}
	if !regexp.MustCompile(`^[0-9a-hjkmnp-tv-z]{8}$`).MatchString(first) {
		t.Fatalf("ID %q is not an eight-character Crockford ID", first)
	}
	other, err := ids.id(accounts.Account{ID: a.ID, Provider: accounts.ProviderClaude})
	if err != nil {
		t.Fatal(err)
	}
	if other == first {
		t.Fatalf("provider-scoped accounts share ID %q", first)
	}
}

func TestV2IdentitiesPersistWithoutRawIdentifiers(t *testing.T) {
	dir := t.TempDir()
	a := accounts.Account{ID: "private-account@example.test", Provider: accounts.ProviderQwenOAuth, AccountID: "immutable-provider-account"}
	first, err := newV2Identities(dir).id(a)
	if err != nil {
		t.Fatal(err)
	}
	second, err := newV2Identities(dir).id(accounts.Account{ID: "renamed@example.test", Provider: a.Provider, AccountID: a.AccountID})
	if err != nil {
		t.Fatal(err)
	}
	if second != first {
		t.Fatalf("re-enrolled account ID = %q, want %q", second, first)
	}

	path := filepath.Join(dir, v2IdentityFile)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{a.ID, a.AccountID} {
		if strings.Contains(string(body), raw) {
			t.Fatalf("identity file contains raw account identifier or public ID %q", raw)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("identity file mode = %o, want 600", info.Mode().Perm())
	}
}

func TestV2IdentitiesDoNotMergeCodexLoginsByWorkspace(t *testing.T) {
	ids := newV2Identities(t.TempDir())
	first, err := ids.id(accounts.Account{ID: "first@example.test", Provider: accounts.ProviderCodex, AccountID: "shared-workspace"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := ids.id(accounts.Account{ID: "second@example.test", Provider: accounts.ProviderCodex, AccountID: "shared-workspace"})
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("different Codex logins share public ID %q", first)
	}
}

func TestV2IdentitiesBlankProviderUsesCodexScope(t *testing.T) {
	ids := newV2Identities("")
	legacy, err := ids.id(accounts.Account{ID: "legacy-codex"})
	if err != nil {
		t.Fatal(err)
	}
	codex, err := ids.id(accounts.Account{ID: "legacy-codex", Provider: accounts.ProviderCodex})
	if err != nil {
		t.Fatal(err)
	}
	if legacy != codex {
		t.Fatalf("blank provider ID %q differs from Codex ID %q", legacy, codex)
	}
}

func TestV2IdentitiesClaudeSourceSurvivesProfileRename(t *testing.T) {
	dir := t.TempDir()
	ids := newV2Identities(dir)
	first, err := ids.id(accounts.Account{ID: "old-profile", Provider: accounts.ProviderClaude, Source: filepath.Join(dir, "claude", "profiles", "shared")})
	if err != nil {
		t.Fatal(err)
	}
	second, err := newV2Identities(dir).id(accounts.Account{ID: "new-profile", Provider: accounts.ProviderClaude, Source: filepath.Join(dir, "claude", "profiles", "shared")})
	if err != nil {
		t.Fatal(err)
	}
	if second != first {
		t.Fatalf("Claude profile ID = %q after rename, want %q", second, first)
	}
}

func TestV2IdentitiesConcurrentInstancesShareIDs(t *testing.T) {
	dir := t.TempDir()
	const workers = 16
	var wg sync.WaitGroup
	ids := make(chan string, workers)
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := newV2Identities(dir).id(accounts.Account{ID: "same-account", Provider: accounts.ProviderKimi})
			if err != nil {
				errs <- err
				return
			}
			ids <- id
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var want string
	for id := range ids {
		if want == "" {
			want = id
		} else if id != want {
			t.Fatalf("concurrent identity IDs differ: %q != %q", id, want)
		}
	}
}

func TestV2IdentitiesRetryCollision(t *testing.T) {
	dir := t.TempDir()
	ids := newV2Identities(dir)
	ids.random = bytes.NewReader(append(bytes.Repeat([]byte{1}, 5), bytes.Repeat([]byte{2}, 5)...))
	first, err := ids.id(accounts.Account{ID: "first", Provider: accounts.ProviderCodex})
	if err != nil {
		t.Fatal(err)
	}
	second, err := ids.id(accounts.Account{ID: "second", Provider: accounts.ProviderCodex})
	if err != nil {
		t.Fatal(err)
	}
	if second == first {
		t.Fatalf("collision was not retried: both IDs are %q", first)
	}
}

func TestV2IdentitiesRejectCorruptStore(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, v2IdentityFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := newV2Identities(dir).id(accounts.Account{ID: "a", Provider: accounts.ProviderCodex}); err == nil {
		t.Fatal("corrupt identity store was accepted")
	}
}
