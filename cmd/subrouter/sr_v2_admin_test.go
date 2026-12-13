package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/proxy"
)

const srV2AdminTestID = "k7m4xp2n"

func srV2AdminFixture(t *testing.T, operations []string, handler http.HandlerFunc) (srRunner, srServerConfig) {
	t.Helper()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/_subrouter/health":
			_, _ = io.WriteString(w, `{"api_v2":true}`)
		case "/api/v2/capabilities":
			_ = json.NewEncoder(w).Encode(map[string]any{"operations": operations})
		default:
			handler(w, req)
		}
	}))
	t.Cleanup(remote.Close)
	return srRunner{client: remote.Client(), out: io.Discard, errOut: io.Discard}, srServerConfig{Name: "fixture", URL: remote.URL}
}

func TestSRV2AccountPolicyUsesTheDiscoveredRevision(t *testing.T) {
	var mutations atomic.Int32
	r, server := srV2AdminFixture(t, []string{"GET /accounts", "GET /admin/accounts/{id}/policy", "PATCH /admin/accounts/{id}/policy"}, func(w http.ResponseWriter, req *http.Request) {
		switch req.Method + " " + req.URL.Path {
		case "GET /api/v2/accounts":
			fmt.Fprintf(w, `{"accounts":[{"id":%q,"pool":"claude"}]}`, srV2AdminTestID)
		case "GET /api/v2/admin/accounts/" + srV2AdminTestID + "/policy":
			_, _ = io.WriteString(w, `{"revision":"current"}`)
		case "PATCH /api/v2/admin/accounts/" + srV2AdminTestID + "/policy":
			mutations.Add(1)
			var patch map[string]bool
			if err := json.NewDecoder(req.Body).Decode(&patch); err != nil || len(patch) != 1 || !patch["enabled"] || req.Header.Get("If-Match") != "current" {
				t.Error("policy mutation did not carry the expected patch and revision")
			}
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":{"code":"revision_conflict","message":"Account policy revision changed"}}`)
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
		}
	})
	if err := r.accountPolicyCommand(t.Context(), server, []string{"enable", "codex", "id:" + srV2AdminTestID}); err == nil || !strings.Contains(err.Error(), "no codex account") {
		t.Fatalf("wrong provider target returned %v", err)
	}
	if err := r.accountPolicyCommand(t.Context(), server, []string{"enable", "claude", "id:" + srV2AdminTestID}); err == nil || !strings.Contains(err.Error(), "HTTP 409") {
		t.Fatalf("stale policy update returned %v", err)
	}
	if mutations.Load() != 1 {
		t.Fatalf("policy sent %d mutations, want one", mutations.Load())
	}
}

func TestSRV2ImportUsesScopedAuthorizationAndRedactsRejection(t *testing.T) {
	const submitted = "synthetic-submitted-value"
	var posts atomic.Int32
	r, server := srV2AdminFixture(t, []string{"GET /admin/imports", "POST /admin/imports"}, func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer synthetic-import-authorization" {
			t.Error("import request did not use the scoped authorization")
		}
		switch req.Method + " " + req.URL.Path {
		case "GET /api/v2/admin/imports":
			_, _ = io.WriteString(w, `{"ok":true,"providers":["codex"]}`)
		case "POST /api/v2/admin/imports":
			posts.Add(1)
			var body serverAccountImportRequest
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Codex == nil || body.Codex.Auth.OpenAIAPIKey != submitted || req.Header.Get("Idempotency-Key") == "" {
				t.Error("import request did not carry the expected payload and idempotency key")
			}
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":{"code":"invalid_payload","message":"Provider rejected %s"}}`, submitted)
		default:
			t.Errorf("unexpected import request %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
		}
	})
	server.AccountImportToken = "synthetic-import-authorization"
	server.AdminToken = "synthetic-admin-authorization"
	ctx := withSRV2Discovery(t.Context())
	err := r.uploadServerAccount(ctx, server, accounts.StoredCodexAccount{Auth: accounts.CodexAuthFile{OpenAIAPIKey: submitted}})
	if err == nil || !strings.Contains(err.Error(), "Provider rejected [redacted]") || strings.Contains(err.Error(), submitted) {
		t.Error("import failure did not report a redacted rejection")
	}
	if posts.Load() != 1 {
		t.Fatalf("import sent %d mutations, want one", posts.Load())
	}
}

func TestSRV2ImportRotatesAnExistingCredentialInPlace(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("SUBROUTER_STATE_DIR", dir)
	const credential = "synthetic-scoped-token"
	ref := proxy.NewAccountRef(accounts.CodexStore{Dir: filepath.Join(dir, "accounts")}, nil, nil)
	handler := (proxy.Server{AccountRef: ref, AccountImportToken: credential}).Handler()
	var posts atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodPost {
			if req.URL.Path != "/api/v2/admin/imports" {
				t.Errorf("unexpected import path %s", req.URL.Path)
			}
			posts.Add(1)
		}
		handler.ServeHTTP(w, req)
	}))
	t.Cleanup(remote.Close)
	runner := srRunner{client: remote.Client()}
	server := srServerConfig{Name: "rotation fixture", URL: remote.URL, AccountImportToken: credential}
	for _, key := range []string{"synthetic-original-model-key", "synthetic-rotated-model-key"} {
		account := accounts.StoredCodexAccount{
			Email: "qwen-token:fixture", Provider: accounts.ProviderQwenToken,
			Auth: accounts.CodexAuthFile{AuthMode: "apikey", OpenAIAPIKey: key},
		}
		if err := runner.uploadServerAccount(withSRV2Discovery(t.Context()), server, account); err != nil {
			t.Fatal(err)
		}
		loaded := ref.All()
		if len(loaded) != 1 || loaded[0].ID != account.Email || loaded[0].Token != key {
			t.Fatal("v2 import did not publish the expected account and active credential")
		}
	}
	if posts.Load() != 2 {
		t.Fatalf("rotation sent %d mutations, want two", posts.Load())
	}
}

func TestSRV2ResetConfirmsExactPreviewAndStopsOnUncertainOutcome(t *testing.T) {
	var mu sync.Mutex
	var keys []string
	var out bytes.Buffer
	r, server := srV2AdminFixture(t, []string{"POST /admin/quota-resets"}, func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/api/v2/admin/quota-resets" {
			t.Errorf("unexpected reset request %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
			return
		}
		mu.Lock()
		keys = append(keys, req.Header.Get("Idempotency-Key"))
		attempt := len(keys)
		mu.Unlock()
		var body struct {
			DryRun    *bool  `json:"dry_run"`
			AccountID string `json:"account_id"`
			Selection string `json:"selection"`
			MinWait   int64  `json:"min_wait_seconds"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.DryRun == nil || body.MinWait != 3600 {
			t.Error("reset did not send an explicit dry-run choice and minimum wait")
			return
		}
		if attempt == 1 {
			if !*body.DryRun || body.Selection != "all" || body.AccountID != "" {
				t.Error("reset did not start with an all-account preview")
			}
			fmt.Fprintf(w, `{"ok":true,"reset":0,"dry_run":true,"results":[{"account_id":%q,"eligible":true,"weekly_wait_seconds":7200},{"account_id":"abcdefgh","eligible":true,"weekly_wait_seconds":7200}]}`, srV2AdminTestID)
			return
		}
		if *body.DryRun || body.Selection != "" || body.AccountID != srV2AdminTestID {
			t.Error("reset did not redeem one exact previewed account")
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"operation_uncertain","message":"Reconcile reset credits before trying again"}}`)
	})
	r.out = &out
	err := r.resetAgainstServer(t.Context(), []string{"--all", "--yes", "--min-wait", "1h"}, &server)
	if err == nil || !strings.Contains(err.Error(), "Reconcile reset credits") || !strings.Contains(out.String(), srV2AdminTestID) {
		t.Fatalf("reset did not report preview and uncertainty: output=%q error=%v", out.String(), err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 2 || keys[0] == "" || keys[1] == "" || keys[0] == keys[1] {
		t.Fatalf("reset requests = %d, want a preview and one mutation with separate idempotency keys", len(keys))
	}
}

func TestSRV2TenantKeyRevocationUsesExactKeyAndRevision(t *testing.T) {
	keyID := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	var reads, mutations atomic.Int32
	r, server := srV2AdminFixture(t, []string{"GET /admin/tenants", "DELETE /admin/tenants/{tenant}/keys/{key}"}, func(w http.ResponseWriter, req *http.Request) {
		switch req.Method + " " + req.URL.Path {
		case "GET /api/v2/admin/tenants":
			reads.Add(1)
			if req.URL.Query().Get("cursor") == "page-two" {
				fmt.Fprintf(w, `{"data":[{"id":"tenant-two","name":"Work","keys":[{"id":%q,"revision":"expected"}]}],"next_cursor":null}`, keyID)
			} else {
				_, _ = io.WriteString(w, `{"data":[{"id":"tenant-one","name":"Other","keys":[]}],"next_cursor":"page-two"}`)
			}
		case "DELETE /api/v2/admin/tenants/tenant-two/keys/" + keyID:
			mutations.Add(1)
			if req.Header.Get("If-Match") != "expected" {
				t.Error("revocation did not carry the selected key revision")
			}
			_, _ = io.WriteString(w, `{"ok":true}`)
		default:
			t.Errorf("unexpected tenant request %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
		}
	})
	if !isV2TenantKeyID(keyID) || isV2TenantKeyID("srt_12345678") {
		t.Fatal("opaque ID and legacy prefix were not distinguished")
	}
	if err := r.tenantKeyRevokeV2(t.Context(), server, "work", keyID); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 2 || mutations.Load() != 1 {
		t.Fatalf("tenant requests = %d reads, %d mutations", reads.Load(), mutations.Load())
	}
}

func TestSRV2CreditGrantRequiresAbsoluteValues(t *testing.T) {
	var writes atomic.Int32
	r, server := srV2AdminFixture(t, []string{"PUT /admin/accounts/{id}/credit"}, func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPut || req.URL.Path != "/api/v2/admin/accounts/"+srV2AdminTestID+"/credit" {
			t.Errorf("unexpected grant request %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
			return
		}
		writes.Add(1)
		var body struct {
			Grant *float64 `json:"grant_usd"`
			Spent *float64 `json:"spent_usd"`
			Until string   `json:"expires_at"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Grant == nil || *body.Grant != 0 || body.Spent != nil || body.Until != "2030-01-01T00:00:00Z" {
			t.Error("grant request did not carry absolute values")
		}
		_, _ = io.WriteString(w, `{"grant_usd":0,"spent_usd":0,"remaining_usd":0,"expires_at":"2030-01-01T00:00:00Z","spent_source":"gateway_estimate"}`)
	})
	flags := flag.NewFlagSet("grant", flag.ContinueOnError)
	amount := flags.Float64("amount", 0, "")
	if err := r.setKeyCreditV2(t.Context(), server, flags, srV2AdminTestID, *amount, "2030-01-01", -1); err == nil || writes.Load() != 0 {
		t.Fatalf("partial grant write returned %v and sent %d requests", err, writes.Load())
	}
	if err := flags.Parse([]string{"--amount", "0"}); err != nil {
		t.Fatal(err)
	}
	if err := r.setKeyCreditV2(t.Context(), server, flags, srV2AdminTestID, *amount, "2030-01-01", -1); err != nil || writes.Load() != 1 {
		t.Fatalf("zero grant write returned %v and sent %d requests", err, writes.Load())
	}
}

func TestSRV2PrepaidBalanceIsIndependentOfAllowance(t *testing.T) {
	cents := 365.0
	a := srV2Account{Pool: "claude", PrepaidBalanceCents: &cents}
	got := a.usageStatus(time.Now())
	if got.ExtraUsage == nil || got.ExtraUsage.CreditsBalance == nil || *got.ExtraUsage.CreditsBalance != 365 || got.ExtraUsage.MonthlyLimit != nil || got.ExtraUsage.IsEnabled {
		t.Fatal("prepaid balance was lost or treated as a grant")
	}
}
