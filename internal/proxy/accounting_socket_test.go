package proxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"oddparts.dev/subrouter/internal/accounting"
	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/session"
)

func newSocketAccountingTestServer(t *testing.T) Server {
	t.Helper()
	dir := t.TempDir()
	ledger, err := accounting.OpenJournal(filepath.Join(dir, "usage"), accounting.JournalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	recorder := accounting.NewRecorder(ledger)
	t.Cleanup(func() {
		if err := recorder.Close(); err != nil {
			t.Error(err)
		}
	})
	sessions, err := session.NewStore(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	return Server{
		Sessions: sessions, MaxBodyBytes: 1 << 20, LocalProxyToken: "fixture",
		Accounting: recorder, TokenUsage: NewTokenUsageRecorder(""),
	}
}

func dialSocketAccountingTestServer(t *testing.T, server Server, path string) (*websocket.Conn, string) {
	t.Helper()
	proxy := httptest.NewServer(server.Handler())
	t.Cleanup(proxy.Close)
	headers := http.Header{"Authorization": {"Bearer fixture"}, "X-Subrouter-Session": {"socket-fixture"}}
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(proxy.URL, "http")+path, headers)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = response.Body.Close()
	id := response.Header.Get("X-Subrouter-Connection-ID")
	if id == "" {
		t.Fatal("upgrade lacks its connection ID")
	}
	return conn, id
}

func socketAccountingEvents(t *testing.T, server Server, want int, connectionID string) []accounting.Event {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		page, err := server.Accounting.Journal.Replay(t.Context(), accounting.ReplayQuery{PoolID: "default"})
		if errors.Is(err, accounting.ErrReplayBusy) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Data) >= want || time.Now().After(deadline) {
			if len(page.Data) != want || len(page.Gaps) != 0 {
				t.Fatalf("journal has %d entries and %d gaps, want %d entries without gaps", len(page.Data), len(page.Gaps), want)
			}
			for _, event := range page.Data {
				if event.Protocol != "websocket" || event.ConnectionID != connectionID || event.RequestID == "" || event.RequestID == connectionID || event.KeyID != "shared" || event.SessionRef == "" {
					t.Fatalf("%s lacks its socket turn correlation", event.Type)
				}
			}
			counts := int64(0)
			for _, event := range page.Data {
				if event.Type == "call.counted" {
					counts++
				}
			}
			rows, err := server.TokenUsage.Rows(time.Now().Add(-time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				counts -= row.Requests
			}
			if counts != 0 {
				t.Fatalf("journal counts differ from the token usage ledger by %d", counts)
			}
			return page.Data
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCodexSocketAccountingUsesOneTurnIDAcrossRetry(t *testing.T) {
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			frame := turnRetryCompleted
			switch sends.Add(1) {
			case 1:
				frame = `{"type":"response.failed","response":{"id":"resp_failed","error":{"code":"server_overloaded"},"usage":{"input_tokens":3,"output_tokens":0}}}`
			case 2:
				frame = `{"type":"response.completed","response":{"id":"resp_success","model":"gpt-6.1-sol","usage":{"input_tokens":8,"output_tokens":2}}}`
			}
			if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	server := newSocketAccountingTestServer(t)
	server.Upstream = mustParseURL(t, upstream.URL)
	server.Accounts = []accounts.Account{{ID: "codex-account", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "fixture-account"}}
	server.codexWebSocketTurnRetryDelay = noTurnRetryDelay
	client, connectionID := dialSocketAccountingTestServer(t, server, "/v1/responses")
	for range 2 {
		if err := client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.1-sol","input":[]}`)); err != nil {
			t.Fatal(err)
		}
		readTurn(t, client)
	}
	events := socketAccountingEvents(t, server, 12, connectionID)
	for i, typ := range []string{"request.started", "attempt.started", "attempt.finished", "attempt.started", "attempt.finished", "call.counted", "request.finished"} {
		if events[i].Type != typ || events[i].RequestID != events[0].RequestID {
			t.Fatalf("event %d lacks %s for the retried turn", i, typ)
		}
	}
	failed, succeeded, count := events[2], events[4], events[5]
	if failed.Outcome != "error" || failed.Usage == nil || int64Value(failed.Usage.Input) != 3 ||
		succeeded.Outcome != "success" || succeeded.Usage == nil || int64Value(succeeded.Usage.Input) != 8 ||
		failed.AttemptID == succeeded.AttemptID || failed.AttemptID != events[1].AttemptID || succeeded.AttemptID != events[3].AttemptID {
		t.Fatal("attempt evidence was lost, combined, or attached to the wrong dispatch")
	}
	if events[3].Attempt != 2 || events[3].Reason != "capacity" || count.AttemptID != succeeded.AttemptID || events[6].Counts != 1 {
		t.Fatal("successful retry was counted incorrectly")
	}
	if failed.ProviderResponseRef == "" || failed.ProviderResponseRef == "resp_failed" || failed.ProviderResponseRef == succeeded.ProviderResponseRef ||
		failed.DurationMS == nil || succeeded.TTFBMS == nil || succeeded.Complete == nil || !*succeeded.Complete {
		t.Fatal("attempt evidence lacks distinct opaque provider references or timing")
	}
	if second := events[7]; second.Type != "request.started" || second.RequestID == events[0].RequestID ||
		events[10].Type != "call.counted" || !events[10].MissingUsage || events[11].Counts != 1 || sends.Load() != 3 {
		t.Fatal("the next socket turn did not retain its identity and missing-usage count")
	}
}

func TestGoogleSocketAccountingSharesPhysicalHTTPAttempt(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1internal:fetchAvailableModels":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":{"gemini-test":{"displayName":"Test","maxTokens":1048576,"maxOutputTokens":65536}}}`)
		case "/v1internal:streamGenerateContent":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"fixture\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":4,\"candidatesTokenCount\":3}}}\n\n")
		default:
			t.Errorf("unexpected fixture upstream path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	server := newSocketAccountingTestServer(t)
	server.AntigravityUpstream = mustParseURL(t, upstream.URL)
	server.Accounts = []accounts.Account{{ID: "google-account", Provider: accounts.ProviderAntigravity, AuthMode: accounts.AuthModeOAuth, Token: "fixture-account"}}
	client, connectionID := dialSocketAccountingTestServer(t, server, "/api/v2/c/openai/responses")
	if err := client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gemini-test","input":"fixture"}`)); err != nil {
		t.Fatal(err)
	}
	var terminal struct {
		Type       string `json:"type"`
		Accounting struct {
			RequestID string `json:"request_id"`
		} `json:"subrouter"`
	}
	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	for terminal.Type != "response.completed" {
		if err := client.ReadJSON(&terminal); err != nil {
			t.Fatal(err)
		}
		switch terminal.Type {
		case "response.failed", "response.incomplete", "error":
			t.Fatalf("Google fixture turn ended with %s", terminal.Type)
		}
	}
	events := socketAccountingEvents(t, server, 5, connectionID)
	for _, event := range events {
		if event.RequestID != terminal.Accounting.RequestID {
			t.Fatal("Google adapter exposed a different ID than the physical attempt")
		}
	}
	var attemptID string
	var count accounting.Event
	for _, event := range events {
		switch event.Type {
		case "attempt.started":
			attemptID = event.AttemptID
		case "attempt.finished":
			if event.Outcome != "success" || event.Usage == nil || int64Value(event.Usage.Input) != 4 {
				t.Fatal("Google HTTP attempt did not preserve its usage")
			}
		case "call.counted":
			count = event
		}
	}
	if attemptID == "" || count.AttemptID != attemptID || events[4].Type != "request.finished" || events[4].Outcome != "success" || events[4].Counts != 1 {
		t.Fatal("Google adapter did not account for exactly one turn and one physical attempt")
	}
}
