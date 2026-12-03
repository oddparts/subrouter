package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
	"oddparts.dev/subrouter/session"
)

func TestWebSocketRetirementPreservesQueuedTurns(t *testing.T) {
	gate := newAdmissionControl()
	gate.limit = 1
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	started := make(chan *websocket.Conn, 8)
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
			started <- conn
		}
	}))
	t.Cleanup(upstream.Close)
	upstreamURL, _ := url.Parse(upstream.URL)
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	lifecycle := NewLifecycle()
	server := httptest.NewServer(Server{
		Upstream: upstreamURL,
		Accounts: []accounts.Account{{ID: "account", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "token"}},
		Sessions: store, SchedulerRef: ref, admission: gate, Lifecycle: lifecycle, MaxBodyBytes: 1 << 20,
	}.Handler())
	t.Cleanup(server.Close)
	connect := func(path string) *websocket.Conn {
		t.Helper()
		conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+path, http.Header{
			"X-Subrouter-Account-ID": {"account"}, "X-Subrouter-Agent": {"codex"}, "X-Subrouter-Session": {path},
		})
		if response != nil && response.Body != nil {
			response.Body.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		return conn
	}
	first, second, idle := connect("/v1/responses"), connect("/v1/responses"), connect("/v1/responses")
	create := []byte(`{"type":"response.create","model":"gpt-6.1-sol"}`)
	if err := first.WriteMessage(websocket.TextMessage, create); err != nil {
		t.Fatal(err)
	}
	var active *websocket.Conn
	select {
	case active = <-started:
	case <-time.After(time.Second):
		t.Fatal("first turn not forwarded")
	}
	if err := second.WriteMessage(websocket.TextMessage, create); err != nil {
		t.Fatal(err)
	}
	waitWebSocketAdmission(t, gate, 1, 1)
	lifecycle.Retire()
	assertRestart := func(conn *websocket.Conn) {
		t.Helper()
		_, _, err := conn.ReadMessage()
		var closed *websocket.CloseError
		if !errors.As(err, &closed) || closed.Code != websocket.CloseServiceRestart {
			t.Fatalf("retirement close = %v", err)
		}
	}
	assertRestart(idle)
	// A new create cannot cancel the earlier queued create on this socket.
	if err := second.WriteMessage(websocket.TextMessage, create); err != nil {
		t.Fatal(err)
	}
	terminal := []byte(`{"type":"response.completed","response":{"id":"first"}}`)
	if err := active.WriteMessage(websocket.TextMessage, terminal); err != nil {
		t.Fatal(err)
	}
	if _, got, err := first.ReadMessage(); err != nil || string(got) != string(terminal) {
		t.Fatalf("first terminal = %q, %v", got, err)
	}
	assertRestart(first)
	select {
	case active = <-started:
	case <-time.After(time.Second):
		t.Fatal("accepted queued turn lost")
	}
	terminal = []byte(`{"type":"response.completed","response":{"id":"second"}}`)
	if err := active.WriteMessage(websocket.TextMessage, terminal); err != nil {
		t.Fatal(err)
	}
	if _, got, err := second.ReadMessage(); err != nil || string(got) != string(terminal) {
		t.Fatalf("queued terminal = %q, %v", got, err)
	}
	assertRestart(second)
	select {
	case <-started:
		t.Fatal("post-retirement create forwarded")
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := lifecycle.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
}

type retirementBlockedConn struct {
	net.Conn
	block     atomic.Bool
	entered   chan struct{}
	release   chan struct{}
	closed    chan struct{}
	writeOnce sync.Once
	closeOnce sync.Once
}

func (c *retirementBlockedConn) Write(body []byte) (int, error) {
	if c.block.Load() {
		c.writeOnce.Do(func() { close(c.entered) })
		select {
		case <-c.release:
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	return c.Conn.Write(body)
}
func (c *retirementBlockedConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

type retirementListener struct {
	net.Listener
	accepted chan *retirementBlockedConn
}

func (l retirementListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	blocked := &retirementBlockedConn{Conn: conn, entered: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
	l.accepted <- blocked
	return blocked, nil
}

func TestWebSocketRetirementWaitsForBlockedTerminalWrite(t *testing.T) {
	for _, cancelClient := range []bool{false, true} {
		t.Run(fmt.Sprint("cancel=", cancelClient), func(t *testing.T) {
			started := make(chan *websocket.Conn, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				started <- conn
				conn.ReadMessage()
			}))
			t.Cleanup(upstream.Close)
			upstreamURL, _ := url.Parse(upstream.URL)
			store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
			if err != nil {
				t.Fatal(err)
			}
			lifecycle := NewLifecycle()
			server := httptest.NewUnstartedServer(Server{Upstream: upstreamURL, Accounts: []accounts.Account{{ID: "account", Provider: accounts.ProviderCodex, AuthMode: accounts.AuthModeOAuth, Token: "token"}}, Sessions: store, Scheduler: selectacct.NewScheduler(nil), Lifecycle: lifecycle, MaxBodyBytes: 1 << 20}.Handler())
			accepted := make(chan *retirementBlockedConn, 1)
			server.Listener = retirementListener{Listener: server.Listener, accepted: accepted}
			server.Start()
			t.Cleanup(server.Close)
			client, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", http.Header{"X-Subrouter-Account-ID": {"account"}, "X-Subrouter-Session": {"blocked"}})
			if response != nil && response.Body != nil {
				response.Body.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { client.Close() })
			transport := <-accepted
			if err := client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.1-sol"}`)); err != nil {
				t.Fatal(err)
			}
			var active *websocket.Conn
			select {
			case active = <-started:
			case <-time.After(time.Second):
				t.Fatal("turn did not reach upstream")
			}
			transport.block.Store(true)
			terminal := []byte(`{"type":"response.completed","response":{"id":"blocked"}}`)
			if err := active.WriteMessage(websocket.TextMessage, terminal); err != nil {
				t.Fatal(err)
			}
			select {
			case <-transport.entered:
			case <-time.After(time.Second):
				t.Fatal("terminal write not blocked")
			}
			lifecycle.Retire()
			select {
			case <-transport.closed:
				t.Fatal("retirement closed blocked terminal output")
			default:
			}
			if lifecycle.ActiveProxyRequests() != 1 {
				t.Fatal("blocked output classified idle")
			}
			if cancelClient {
				if err := client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.1-sol"}`)); err != nil {
					t.Fatal(err)
				}
				client.Close()
			} else {
				close(transport.release)
				client.SetReadDeadline(time.Now().Add(time.Second))
				if _, body, err := client.ReadMessage(); err != nil || string(body) != string(terminal) {
					t.Fatalf("terminal = %q, %v", body, err)
				}
				_, _, err := client.ReadMessage()
				var closed *websocket.CloseError
				if !errors.As(err, &closed) || closed.Code != websocket.CloseServiceRestart {
					t.Fatalf("close = %v", err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := lifecycle.WaitIdle(ctx); err != nil {
				transport.Close() // Release fixture even on failure.
				t.Fatal(err)
			}
		})
	}
}
