package proxy

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestV2EventsReplayCoalescesAndRejectsForeignCursors(t *testing.T) {
	hub := newV2EventHub()
	alice, bob := "alice", "bob"
	start := hub.cursor(alice, 0)
	hub.publish("models.changed")
	hub.publish("accounts.changed")
	hub.publish("models.changed")

	got := hub.replay(alice, start)
	if len(got) != 2 || got[0].kind != "accounts.changed" || got[1].kind != "models.changed" {
		t.Fatalf("replay = %+v", got)
	}
	if got := hub.replay(bob, start); len(got) != 1 || got[0].kind != "resync" {
		t.Fatalf("foreign cursor replay = %+v", got)
	}
	for range v2EventHistory {
		hub.publish("usage.changed")
	}
	if got := hub.replay(alice, start); len(got) != 1 || got[0].kind != "resync" {
		t.Fatalf("expired cursor replay = %+v", got)
	}
}

func TestV2EventsRouteAuthenticatesAndFlushes(t *testing.T) {
	const token = "event-test-bearer"
	server := httptest.NewServer(Server{LocalProxyToken: token}.Handler())
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, test := range []struct {
		bearer string
		status int
	}{{"", http.StatusUnauthorized}, {token, http.StatusOK}} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v2/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		if test.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+test.bearer)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != test.status {
			t.Fatalf("event route responded with %s, want %d", resp.Status, test.status)
		}
		if test.status == http.StatusOK {
			if id, _ := readV2EventFrame(t, bufio.NewScanner(resp.Body)); id == "" {
				t.Fatal("event route flushed without a resume cursor")
			}
		}
	}
}

func TestV2EventsFlushReconnectAndRevoke(t *testing.T) {
	hub := newV2EventHub()
	hub.interval = 10 * time.Millisecond
	hub.heartbeat = 20 * time.Millisecond
	ref := &AccountRef{}
	server := Server{v2Events: hub, AccountRef: ref}
	var permitted atomic.Bool
	permitted.Store(true)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.v2EventsHandler(w, r.WithContext(withV2EventAuthorization(r.Context(), permitted.Load)))
	}))
	t.Cleanup(httpServer.Close)
	client := httpServer.Client()
	client.Timeout = 3 * time.Second
	open := func(lastID string) (*http.Response, *bufio.Scanner) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, httpServer.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Last-Event-ID", lastID)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp, bufio.NewScanner(resp.Body)
	}
	resp, stream := open("")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("opening stream = %s (%s)", resp.Status, resp.Header.Get("Content-Type"))
	}
	id, kind := readV2EventFrame(t, stream)
	if id == "" || kind != "" {
		t.Fatalf("initial frame has cursor = %t, event = %q", id != "", kind)
	}
	resp.Body.Close()

	ref.mu.Lock()
	ref.accountGeneration++
	ref.mu.Unlock()
	resp, stream = open(id)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reconnecting stream = %s", resp.Status)
	}
	ref.usageStatusMu.Lock()
	ref.usageStatusAt = time.Now()
	ref.usageStatusMu.Unlock()
	for _, want := range []string{"accounts.changed", "models.changed", "usage.changed"} {
		for {
			_, kind := readV2EventFrame(t, stream)
			if kind != "" {
				if kind != want {
					t.Fatalf("reconnect frame = %q, want %q", kind, want)
				}
				break
			}
		}
	}
	permitted.Store(false)
	for stream.Scan() {
		if strings.HasPrefix(stream.Text(), "event:") {
			t.Fatal("revoked stream delivered an event")
		}
	}
	if stream.Err() != nil {
		t.Fatalf("revoked stream did not close cleanly: %v", stream.Err())
	}
	resp, _ = open(id)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("revoked reconnect = %s", resp.Status)
	}
}

func TestV2EventsAdmissionReleasesCapacity(t *testing.T) {
	hub := newV2EventHub()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v2/events", nil)
	server := Server{v2Events: hub}
	principal := server.v2ReceiptPrincipal(request)
	acquired := 0
	t.Cleanup(func() {
		for range acquired {
			hub.release(principal)
		}
	})
	for range v2EventPrincipalLimit {
		if !hub.acquire(principal) {
			t.Fatal("subscription rejected below principal limit")
		}
		acquired++
	}
	rejected := httptest.NewRecorder()
	server.v2EventsHandler(rejected, request)
	if rejected.Code != http.StatusServiceUnavailable || rejected.Header().Get("Retry-After") == "" {
		t.Fatalf("over-capacity response = %d, Retry-After = %q", rejected.Code, rejected.Header().Get("Retry-After"))
	}
	other := "bob"
	if !hub.acquire(other) {
		t.Fatal("one principal exhausted the entire pool")
	}
	hub.release(other)
	hub.release(principal)
	acquired--
	if !hub.acquire(principal) {
		t.Fatal("closing a subscription did not restore capacity")
	}
	acquired++
}

func TestV2EventsSlowReaderDoesNotBlockPublisher(t *testing.T) {
	hub := newV2EventHub()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v2/events", nil)
	writer := &v2StalledEventWriter{
		ResponseWriter: httptest.NewRecorder(),
		started:        make(chan struct{}),
		resume:         make(chan struct{}),
	}
	server := Server{v2Events: hub}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		server.v2EventsHandler(writer, request)
	}()
	defer func() {
		close(writer.resume)
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("stream stayed open after the write timed out")
		}
	}()
	select {
	case <-writer.started:
	case <-time.After(time.Second):
		t.Fatal("stream never entered write")
	}
	if deadline := time.Until(writer.deadline); deadline <= 0 || deadline > v2EventWriteTimeout {
		t.Fatalf("stream write deadline is out of bounds: %v", deadline)
	}

	published := make(chan struct{})
	go func() {
		hub.publish("usage.changed")
		close(published)
	}()
	select {
	case <-published:
	case <-time.After(time.Second):
		t.Fatal("event publisher waited for a slow reader")
	}
	select {
	case <-finished:
		t.Fatal("writer returned before being resumed")
	default:
	}
}

type v2StalledEventWriter struct {
	http.ResponseWriter
	deadline time.Time
	started  chan struct{}
	resume   chan struct{}
}

func (w *v2StalledEventWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func (w *v2StalledEventWriter) Write([]byte) (int, error) {
	close(w.started)
	<-w.resume
	return 0, os.ErrDeadlineExceeded
}

func readV2EventFrame(t *testing.T, stream *bufio.Scanner) (id, kind string) {
	t.Helper()
	for stream.Scan() {
		line := stream.Text()
		if line == "" {
			return id, kind
		}
		if value, ok := strings.CutPrefix(line, "id: "); ok {
			id = value
		}
		if value, ok := strings.CutPrefix(line, "event: "); ok {
			kind = value
		}
	}
	t.Fatalf("stream ended before an event: %v", stream.Err())
	return "", ""
}
