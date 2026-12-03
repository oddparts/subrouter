package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	agentclaude "oddparts.dev/subrouter/internal/agents/claude"
	"oddparts.dev/subrouter/internal/tenant"
	"oddparts.dev/subrouter/selectacct"
)

func TestClaudeAccountRenamePreservesDirectoryPolicyAndSessions(t *testing.T) {
	_, ref, _, store, sessions := newAccountPolicyAdminServer(t)
	profile, _ := store.FindProfile("shared")
	credentialPath := filepath.Join(store.ClaudeConfigDir("shared"), ".credentials.json")
	before, err := os.ReadFile(credentialPath)
	if err != nil {
		t.Fatal(err)
	}
	policy := accounts.AccountPolicy{Enabled: false, Priority: 17}
	if err := ref.policyStore.Update(accounts.ProviderClaude, "shared", policy); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"claude", "codex"} {
		if _, err := sessions.Put(agent, "ongoing", "shared", ""); err != nil {
			t.Fatal(err)
		}
	}
	server := Server{AccountRef: ref, Sessions: sessions, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), ScoreAccounts: func(context.Context, []accounts.Account) ([]selectacct.Score, int) {
		t.Error("rename fetched provider usage")
		return nil, 0
	}}
	resp := httptest.NewRecorder()
	server.Handler().ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/_subrouter/accounts/claude/shared/rename", strings.NewReader(`{"name":"renamed"}`)))
	if resp.Code != 200 {
		t.Fatalf("rename=%d: %s", resp.Code, resp.Body.String())
	}
	renamed, found := store.FindProfile("renamed")
	if !found || renamed.Dir != profile.Dir || renamed.CreatedAt != profile.CreatedAt {
		t.Fatalf("renamed profile=%+v, old=%+v", renamed, profile)
	}
	if _, found := store.FindProfile("shared"); found {
		t.Fatal("old profile name remained")
	}
	after, err := os.ReadFile(credentialPath)
	if err != nil || string(after) != string(before) {
		t.Fatal("rename changed the credential or moved its directory")
	}
	got, err := ref.policyStore.Load(accounts.ProviderClaude, "renamed")
	if err != nil || got != policy {
		t.Fatalf("renamed policy=%+v error=%v", got, err)
	}
	claude, _ := sessions.Get("claude", "ongoing")
	codex, _ := sessions.Get("codex", "ongoing")
	if claude.AccountID != "renamed" || codex.AccountID != "shared" {
		t.Fatalf("session identities Claude=%s Codex=%s", claude.AccountID, codex.AccountID)
	}
}

func TestClaudeAccountRenameCollisionAndCancellationDoNotMutate(t *testing.T) {
	_, ref, _, store, sessions := newAccountPolicyAdminServer(t)
	if _, err := store.CreateProfile("existing"); err != nil {
		t.Fatal(err)
	}
	server := Server{AccountRef: ref, Sessions: sessions}
	if err := server.renameClaudeAccount(t.Context(), "shared", "EXISTING"); !errors.Is(err, agentclaude.ErrProfileRenameConflict) {
		t.Fatalf("collision=%v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := server.renameClaudeAccount(ctx, "shared", "renamed"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled rename=%v", err)
	}
	if _, ok := store.FindProfile("shared"); !ok {
		t.Fatal("failed rename removed source")
	}
	if _, ok := store.FindProfile("renamed"); ok {
		t.Fatal("cancelled rename registered target")
	}
	if active, err := accountRollbackActive(ref.store.StoreDir()); err != nil || active {
		t.Fatalf("failed rename left active journal=%v error=%v", active, err)
	}
}

func TestClaudeAccountRenameJournalRecoversAfterRegistryCommit(t *testing.T) {
	_, ref, _, store, sessions := newAccountPolicyAdminServer(t)
	profile, _ := store.FindProfile("shared")
	policy := accounts.AccountPolicy{Enabled: false, Priority: 23}
	if err := ref.policyStore.Update(accounts.ProviderClaude, "shared", policy); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Put("claude", "ongoing", "shared", ""); err != nil {
		t.Fatal(err)
	}
	j := accountRollbackJournal{Version: accountRollbackJournalVersion, Target: accountRollbackTargetClaudeRename, TargetID: "shared", RenameTo: "renamed", TargetInstanceDir: profile.Dir, TargetStoreDir: store.Dir, PolicyStorePath: ref.policyStore.Path(), SessionStorePath: sessions.Path(), RenamePolicy: &policy, Progress: accountRollbackPrepared}
	if err := writeAccountRollbackJournal(ref.store.StoreDir(), j); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RenameProfileContext(t.Context(), "shared", "renamed", profile.Dir, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcileClaudeAccountRename(t.Context(), ref.store.StoreDir(), j, func(string) error { return errors.New("injected publication failure") }); err == nil {
		t.Fatal("injected failure ignored")
	}
	if active, err := accountRollbackActive(ref.store.StoreDir()); err != nil || !active {
		t.Fatalf("partial rename not fenced: %v %v", active, err)
	}
	recovered, err := OpenAccountRef(ref.store, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range recovered.All() {
		if a.Provider == accounts.ProviderClaude && a.ID == "renamed" {
			found = true
		}
	}
	if !found {
		t.Fatal("recovered account not published")
	}
	if active, err := accountRollbackActive(ref.store.StoreDir()); err != nil || active {
		t.Fatalf("completed rename journal retained: %v %v", active, err)
	}
	got, err := ref.policyStore.Load(accounts.ProviderClaude, "renamed")
	if err != nil || got != policy {
		t.Fatalf("recovered policy=%+v error=%v", got, err)
	}
	assignment, _ := sessions.Get("claude", "ongoing")
	if assignment.AccountID != "renamed" {
		t.Fatal("recovery lost session identity")
	}
}

func TestTenantClaudeRenameHonorsCapabilityAndPoolScope(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	const use = "srt_11111111111111111111111111111111"
	const manage = "srt_22222222222222222222222222222222"
	created, err := registry.EnsureExternalRestricted("rename", "rename", manage, []tenant.Capability{tenant.CapabilityManageAccounts})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.EnsureExternalRestricted("rename", "rename", use, []tenant.Capability{tenant.CapabilityUse}); err != nil {
		t.Fatal(err)
	}
	store := agentclaude.Store{Dir: filepath.Join(registry.Dir(created.ID), "codex")}
	if _, err := store.CreateProfile("shared"); err != nil {
		t.Fatal(err)
	}
	if err := store.ImportProfileCredential("shared", agentclaude.CredentialInfo{AccessToken: "fixture", RefreshToken: "refresh"}); err != nil {
		t.Fatal(err)
	}
	base := Server{}
	handler := (&MultiTenant{Registry: registry, Base: base}).Handler(base.Handler())
	for _, tc := range []struct {
		key  string
		want int
	}{{use, 403}, {manage, 200}} {
		r := httptest.NewRequest("POST", "/t/"+tc.key+"/_subrouter/accounts/claude/shared/rename", strings.NewReader(`{"name":"renamed"}`))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("tenant rename=%d want%d: %s", w.Code, tc.want, w.Body.String())
		}
	}
}

func TestClaudeRenameWaitsForPublishedRefreshAndKeepsRotatedPair(t *testing.T) {
	_, ref, _, store, sessions := newAccountPolicyAdminServer(t)
	if err := store.ImportProfileCredential("shared", agentclaude.CredentialInfo{AccessToken: "old-access", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(-time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	profile, _ := store.FindProfile("shared")
	started, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-release
		cancel() // Consuming the grant must persist even when the caller leaves.
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"rotated-access","refresh_token":"rotated-refresh","expires_in":3600}`)), Request: r}, nil
	})}
	refreshed := make(chan error, 1)
	go func() {
		refreshed <- WithAccountDiskMutationPublication(ctx, ref.store.StoreDir(), func(publish func() error) error {
			_, _, _, err := store.RefreshCredentialDetailsIfExpiredBeforeRefresh(ctx, client, profile, publish)
			return err
		})
	}()
	<-started
	renamed := make(chan error, 1)
	go func() {
		renamed <- (Server{AccountRef: ref, Sessions: sessions}).renameClaudeAccount(t.Context(), "shared", "renamed")
	}()
	select {
	case err := <-renamed:
		close(release)
		<-refreshed
		t.Fatalf("rename passed active publication: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if err := <-refreshed; err != nil {
		t.Fatal(err)
	}
	if err := <-renamed; err != nil {
		t.Fatal(err)
	}
	credential, err := store.ReadCredential(t.Context(), store.ClaudeConfigDir("renamed"))
	if err != nil || credential == nil || credential.RefreshToken != "rotated-refresh" {
		t.Fatal("published refresh pair lost during rename")
	}
}

func TestClaudeRenameCannotEvadeServingHolds(t *testing.T) {
	for _, kind := range []string{"account quota", "model quota", "measured model quota", "model incompatibility", "credit", "admission"} {
		t.Run(kind, func(t *testing.T) {
			_, ref, _, store, sessions := newAccountPolicyAdminServer(t)
			server := Server{AccountRef: ref, Sessions: sessions, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), admission: newAdmissionControl()}
			until := time.Now().Add(time.Hour)
			server.SchedulerRef.MarkExhaustedUntil(accounts.ProviderCodex, "shared", "", until)
			switch kind {
			case "account quota":
				server.SchedulerRef.MarkExhaustedUntil(accounts.ProviderClaude, "shared", "", until)
			case "model quota":
				server.SchedulerRef.MarkExhaustedUntil(accounts.ProviderClaude, "shared", "future-model", until)
			case "measured model quota":
				server.SchedulerRef.Set(selectacct.NewScheduler([]selectacct.Score{{Provider: accounts.ProviderClaude, AccountID: "shared", Headroom: 1, ShortHeadroom: 1, ModelScores: map[string]selectacct.Score{selectacct.ModelKey("future-model"): {Provider: accounts.ProviderClaude, AccountID: "shared", Headroom: 0, ShortHeadroom: 0, ExhaustedResetAt: until}}}}))
				server.SchedulerRef.MarkExhaustedUntil(accounts.ProviderCodex, "shared", "", until)
			case "model incompatibility":
				server.SchedulerRef.MarkModelIncompatibleUntil(accounts.ProviderClaude, "shared", "future-model", until)
			case "credit":
				server.SchedulerRef.MarkCreditExhaustedUntil(accounts.ProviderClaude, "shared", until)
			case "admission":
				server.admission.pause(admissionKeyFor(accounts.ProviderClaude, "shared", "future-model"), until)
			}
			w := httptest.NewRecorder()
			server.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/_subrouter/accounts/claude/shared/rename", strings.NewReader(`{"name":"renamed"}`)))
			if w.Code != 409 || w.Header().Get("Retry-After") == "" {
				t.Fatalf("held rename=%d retry-after=%q: %s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
			}
			if _, ok := store.FindProfile("shared"); !ok {
				t.Fatal("held rename removed source")
			}
			if _, ok := store.FindProfile("renamed"); ok {
				t.Fatal("held rename evaded source hold")
			}
			if _, blocked := server.SchedulerRef.BlockedUntilFor(accounts.ProviderCodex, "shared", "", time.Now()); !blocked {
				t.Fatal("Claude refusal changed same-label Codex hold")
			}
		})
	}
}

func TestClaudeRenameIgnoresExpiredAndOtherProviderHolds(t *testing.T) {
	_, ref, _, store, sessions := newAccountPolicyAdminServer(t)
	server := Server{AccountRef: ref, Sessions: sessions, SchedulerRef: selectacct.NewSchedulerRef(selectacct.NewScheduler(nil)), admission: newAdmissionControl()}
	server.SchedulerRef.MarkExhaustedUntil(accounts.ProviderClaude, "shared", "future-model", time.Now().Add(-time.Second))
	server.SchedulerRef.MarkExhaustedUntil(accounts.ProviderCodex, "shared", "", time.Now().Add(time.Hour))
	if err := server.renameClaudeAccount(t.Context(), "shared", "renamed"); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.FindProfile("renamed"); !ok {
		t.Fatal("expired hold blocked rename")
	}
}
