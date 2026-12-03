package proxy

import (
	"sync"

	"github.com/gorilla/websocket"
)

// Count queued turns as accepted work until their terminal write completes.
type webSocketRetirement struct {
	lifecycle *Lifecycle
	mu        sync.Mutex
	pending   int
	done      chan struct{}
	closed    bool
}

func newWebSocketRetirement(lifecycle *Lifecycle) *webSocketRetirement {
	return &webSocketRetirement{lifecycle: lifecycle, done: make(chan struct{})}
}

func (r *webSocketRetirement) accept(opcode int, body []byte) bool {
	if opcode != websocket.TextMessage {
		return true
	}
	if _, create := codexWebSocketRequestModelEvent(body); !create {
		return true
	}
	// Share retirement's gate so every complete create belongs unambiguously
	// to either the retiring generation or the client's next connection.
	r.lifecycle.gateMu.Lock()
	defer r.lifecycle.gateMu.Unlock()
	if r.lifecycle.retired.Load() {
		return false
	}
	r.mu.Lock()
	r.pending++
	r.mu.Unlock()
	return true
}

func (r *webSocketRetirement) finish() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending > 0 {
		r.pending--
	}
	r.closeIfIdle()
}

func (r *webSocketRetirement) retire() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeIfIdle()
}

func (r *webSocketRetirement) closeIfIdle() {
	if r.lifecycle.Retired() && r.pending == 0 && !r.closed {
		r.closed = true
		close(r.done)
	}
}
