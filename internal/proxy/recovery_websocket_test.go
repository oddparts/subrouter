package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/manaflow-ai/subrouter/internal/accounts"
	"github.com/manaflow-ai/subrouter/selectacct"
)

func TestWebSocketRequestThrottleDoesNotMarkAccountQuota(t *testing.T) {
	const failure = `{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded","message":"Request rate exceeded. Retry later."}}}`
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err = conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(failure))
	}))
	defer upstream.Close()
	scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	server := Server{Accounts: []accounts.Account{{ID: "oauth:a", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "test-token"}}, Sessions: newSessionStore(t), SchedulerRef: scheduler, Upstream: mustParseURL(t, upstream.URL), MaxBodyBytes: 4096}
	front := httptest.NewServer(server.Handler())
	defer front.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(front.URL, "http")+"/v1/responses", http.Header{"X-Subrouter-Session": []string{"throttle"}, "X-Subrouter-Model": []string{"gpt-test"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if err = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-test"}`)); err != nil {
		t.Fatal(err)
	}
	_, body, err := conn.ReadMessage()
	if err != nil || string(body) != failure {
		t.Fatalf("failure=%s err=%v; transient event must not become an account quota reroute", body, err)
	}
	if scheduler.Get().Exhausted(accounts.ProviderCodex, "oauth:a") {
		t.Fatal("request throttle marked account quota exhausted")
	}
}
