package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func TestSRV2DiscoveryRequiresHealthAdvertisement(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		paths = append(paths, request.URL.Path)
		fmt.Fprint(w, `{"ok":true}`)
	}))
	t.Cleanup(server.Close)

	runner := srRunner{client: server.Client()}
	client, err := runner.serverV2Client(t.Context(), srServerConfig{URL: server.URL}, time.Second)
	if err != nil || client != nil {
		t.Fatalf("legacy discovery returned client=%t, err=%v", client != nil, err)
	}
	if want := []string{"/_subrouter/health"}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("requests = %v, want %v", paths, want)
	}
}

func TestSRV2DiscoveryCachesByScopeAndPreservesDenial(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		paths = append(paths, request.URL.Path)
		switch request.URL.Path {
		case "/_subrouter/health":
			fmt.Fprint(w, `{"ok":true,"api_v2":true}`)
		case "/api/v2/capabilities":
			if request.Header.Get("Authorization") == "Bearer other-scope" {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"error":{"code":"permission_error","message":"Access denied"}}`)
				return
			}
			fmt.Fprint(w, `{"operations":["GET /usage"]}`)
		default:
			t.Errorf("unexpected request to %s", request.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	ctx := withSRV2Discovery(t.Context())
	runner := srRunner{client: server.Client()}
	config := srServerConfig{URL: server.URL, AdminToken: "fixture"}
	var health struct {
		APIV2 bool `json:"api_v2"`
	}
	if err := runner.fetchLegacyServerHealth(ctx, config, &health); err != nil || !health.APIV2 {
		t.Fatalf("deployment health = %+v, %v", health, err)
	}
	for range 2 {
		client, err := runner.serverV2Client(ctx, config, time.Second)
		if err != nil || !client.supports(http.MethodGet, "/usage") || client.supports(http.MethodPost, "/usage") {
			t.Fatalf("incorrect capabilities, err=%v", err)
		}
	}
	config.AdminToken = "other-scope"
	client, err := runner.serverV2Client(ctx, config, time.Second)
	if client != nil || err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("denied discovery returned client=%t, err=%v", client != nil, err)
	}
	want := []string{"/_subrouter/health", "/api/v2/capabilities", "/_subrouter/health", "/api/v2/capabilities"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("requests = %v, want %v", paths, want)
	}
}

func TestSRV2StatusUsesAdvertisedSnapshotAndKeepsLegacyPrivilege(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		requests = append(requests, request.URL.RequestURI())
		switch request.URL.Path {
		case "/_subrouter/health":
			fmt.Fprint(w, `{"api_v2":true}`)
		case "/api/v2/capabilities":
			fmt.Fprint(w, `{"operations":["GET /usage"]}`)
		case "/api/v2/usage":
			fmt.Fprint(w, `{"as_of":"2026-12-12T01:10:00Z","partial":true,"accounts":[{"id":"k7m4xp2n","pool":"codex","plan":"pro","state":"login_required","windows":[{"id":"weekly","seconds":604800,"models":[],"unit":"percentage_point","used":0,"observed_at":"2026-12-12T01:00:00Z"},{"id":"short","unit":"percentage_point","used":null}]}]}`)
		case "/_subrouter/usage-status":
			fmt.Fprint(w, `[{"id":"legacy","email":"visible@example.com","provider":"codex"}]`)
		default:
			t.Errorf("unexpected request %s", request.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	runner := srRunner{client: server.Client()}
	config := srServerConfig{Name: "fixture", URL: server.URL}
	statuses, ok, err := runner.fetchServerStatusUsage(t.Context(), config)
	if err != nil || !ok || len(statuses) != 1 {
		t.Fatalf("snapshot = %v, %v, %v", statuses, ok, err)
	}
	status := statuses[0]
	if status.ID != "k7m4xp2n" || status.Error != "login required" || status.UsageObservation.State != accounts.ObservationStale ||
		len(status.Windows) != 1 || status.Windows[0].UsedPercent != 0 {
		t.Fatalf("translated snapshot = %+v", status)
	}
	config.AdminToken = "fixture-admin"
	statuses, ok, err = runner.fetchServerStatusUsage(t.Context(), config)
	if err != nil || !ok || len(statuses) != 1 || statuses[0].Email != "visible@example.com" {
		t.Fatalf("privileged snapshot = %v, %v, %v", statuses, ok, err)
	}
	want := []string{"/_subrouter/health", "/api/v2/capabilities", "/api/v2/usage?snapshot=1", "/_subrouter/usage-status?snapshot=1"}
	if !reflect.DeepEqual(requests, want) {
		t.Fatalf("requests = %v, want %v", requests, want)
	}
}

func TestSRV2ListOpaqueIDsUsesExistingScope(t *testing.T) {
	var out bytes.Buffer
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer fixture-admin" {
			t.Error("missing administrator authorization")
		}
		switch request.URL.Path {
		case "/_subrouter/health":
			fmt.Fprint(w, `{"api_v2":true}`)
		case "/api/v2/capabilities":
			fmt.Fprint(w, `{"operations":["GET /accounts","GET /sessions"]}`)
		case "/api/v2/accounts":
			fmt.Fprint(w, `{"accounts":[{"id":"k7m4xp2n","pool":"codex","plan":"pro","state":"disabled_by_provider"}]}`)
		default:
			t.Errorf("unexpected request %s", request.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	runner := srRunner{client: server.Client(), out: &out}
	config := srServerConfig{Name: "fixture", URL: server.URL, AdminToken: "fixture-admin"}
	if err := runner.listServerAccounts(t.Context(), config, []string{"--opaque-ids"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "k7m4xp2n  codex/pro  disabled by provider") {
		t.Fatalf("inventory = %q", out.String())
	}
}

func TestSRV2SessionKeepsCachedUsageOnLookupError(t *testing.T) {
	var lookupError atomic.Int32
	var usageReads atomic.Int32
	now := time.Now().UTC()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch strings.TrimPrefix(request.URL.Path, "/t/"+testTenantKey) {
		case "/_subrouter/health":
			fmt.Fprint(w, `{"api_v2":true}`)
		case "/api/v2/capabilities":
			fmt.Fprint(w, `{"operations":["GET /sessions/{agent}/{session_id}","GET /usage"]}`)
		case "/api/v2/sessions/claude/session-1":
			switch lookupError.Load() {
			case http.StatusForbidden:
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"error":{"code":"permission_error","message":"Access denied"}}`)
				return
			case http.StatusNotFound:
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error":{"code":"session_not_found","message":"Session assignment not found"}}`)
				return
			}
			fmt.Fprint(w, `{"agent":"claude","session_id":"ses_opaque","account_id":"k7m4xp2n","active":true}`)
		case "/api/v2/usage":
			usageReads.Add(1)
			observed := now.Format(time.RFC3339)
			fmt.Fprintf(w, `{"as_of":%q,"accounts":[{"id":"k7m4xp2n","pool":"claude","auth_mode":"oauth","plan":"max","state":"serving","windows":[{"id":"five_hour","seconds":18000,"unit":"percentage_point","used":40,"observed_at":%q}]}]}`, observed, observed)
		default:
			t.Errorf("unexpected request to %s", request.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	store := accounts.CodexStore{Dir: t.TempDir()}
	config := srServerConfig{Name: "fixture", URL: server.URL}
	if err := defaultSRServerStore(store).save(srServerFile{Servers: []srServerConfig{config}}); err != nil {
		t.Fatal(err)
	}
	ledger := newSessionLedger(store.StoreDir())
	launch, err := ledger.startLaunch(sessionLaunchRecord{Agent: "claude", Server: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ledger.observe(sessionObservation{Agent: "claude", SessionID: "session-1", LaunchID: launch.ID, AccountID: "legacy-id"}); err != nil {
		t.Fatal(err)
	}
	runner := srRunner{store: store, client: server.Client()}
	view, switched := runner.observeSession(t.Context(), ledger, launch, "claude", "session-1", nil)
	if switched != nil || view.PublicScope == "" || view.Plan != "max" || view.AccountID != "k7m4xp2n" || len(view.Windows) != 1 {
		t.Fatalf("first view = %+v, switch = %+v", view, switched)
	}
	if _, ok := preferredAccountForResume(ledger, "claude", "session-1"); ok {
		t.Fatal("opaque account ID was offered to the legacy launcher")
	}
	lookupError.Store(http.StatusForbidden)
	view, _ = runner.observeSession(t.Context(), ledger, launch, "claude", "session-1", nil)
	if !view.Stale || !view.Denied || view.Plan != "max" || len(view.Windows) != 1 || usageReads.Load() != 1 {
		t.Fatalf("view on denied lookup = %+v, usage requests = %d", view, usageReads.Load())
	}

	config.TenantKey = testTenantKey
	if err := defaultSRServerStore(store).save(srServerFile{Servers: []srServerConfig{config}}); err != nil {
		t.Fatal(err)
	}
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			lookupError.Store(int32(status))
			online, _ := runner.observeSession(t.Context(), ledger, launch, "claude", "session-1", nil)
			local, _ := localSessionView(ledger, launch, "claude", "session-1", nil)
			for _, view := range []sessionStatusView{online, local} {
				if view.AccountID != "" || view.Plan != "" || len(view.Windows) != 0 {
					t.Fatal("session displayed the former scope's assignment")
				}
				if view.Denied != (status == http.StatusForbidden) {
					t.Fatalf("denial flag = %v after lookup returned %d", view.Denied, status)
				}
			}
		})
	}
}

func TestSRV2TokenReportFollowsCursorAndPreservesLatency(t *testing.T) {
	var out bytes.Buffer
	now := time.Date(2026, 12, 12, 1, 2, 3, 0, time.UTC)
	var cursors []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/_subrouter/health":
			fmt.Fprint(w, `{"api_v2":true}`)
		case "/api/v2/capabilities":
			fmt.Fprint(w, `{"operations":["GET /usage/tokens"]}`)
		case "/api/v2/usage/tokens":
			query := request.URL.Query()
			if query.Get("from") != "2026-12-11T01:00:00Z" || query.Get("to") != now.Format(time.RFC3339) {
				t.Errorf("range = %v", query)
			}
			cursors = append(cursors, query.Get("cursor"))
			if query.Get("cursor") == "page-2" {
				fmt.Fprint(w, `{"data":[{"provider":"codex","requests":2}],"next_cursor":null}`)
			} else {
				fmt.Fprint(w, `{"data":[{"provider":"codex","requests":1,"ttfb_count":1,"ttfb_seconds_max":0.125,"ttfb_buckets":[1]}],"next_cursor":"page-2"}`)
			}
		default:
			t.Errorf("unexpected request %s", request.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	runner := srRunner{client: server.Client(), out: &out}
	client, err := runner.serverV2Client(t.Context(), srServerConfig{URL: server.URL}, time.Second)
	if err != nil || !client.supports(http.MethodGet, "/usage/tokens") {
		t.Fatalf("token usage capability: %v", err)
	}
	rows, err := client.fetchTokenUsage(t.Context(), now)
	if err != nil || len(rows) != 2 || rows[0].TTFBMsMax != 125 || len(rows[0].TTFBMsBuckets) != 1 {
		t.Fatalf("rows = %v, %v", rows, err)
	}
	lines := tokenUsageStatusLines(rows, "24h")
	if len(lines) != 1 || !strings.Contains(lines[0], "3 turns") || !strings.Contains(lines[0], "TTFB p95") {
		t.Fatalf("summary = %v", lines)
	}
	if want := []string{"", "page-2"}; !reflect.DeepEqual(cursors, want) {
		t.Fatalf("cursors = %v, want %v", cursors, want)
	}
}
