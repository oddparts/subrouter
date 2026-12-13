package proxy

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	v2EventHistory        = 128
	v2EventPoolLimit      = 32
	v2EventPrincipalLimit = 4
	v2EventWriteTimeout   = 5 * time.Second
)

var v2EventProcessSlots = make(chan struct{}, 128)

type v2EventHub struct {
	cipher    cipher.AEAD
	interval  time.Duration
	heartbeat time.Duration

	mu          sync.Mutex
	sequence    uint64
	history     [v2EventHistory]string
	connections int
	principals  map[string]int

	observeMu   sync.Mutex
	observedAt  time.Time
	generation  uint64
	diskVersion string
	usageAt     time.Time
}

type v2Event struct {
	sequence uint64
	kind     string
}

func newV2EventHub() *v2EventHub {
	var key [32]byte
	rand.Read(key[:])
	block, _ := aes.NewCipher(key[:])
	seal, _ := cipher.NewGCMWithRandomNonce(block)
	return &v2EventHub{
		cipher: seal, interval: 2 * time.Second, heartbeat: 15 * time.Second,
		principals: make(map[string]int),
	}
}

func (h *v2EventHub) acquire(principal string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.connections >= v2EventPoolLimit || h.principals[principal] >= v2EventPrincipalLimit {
		return false
	}
	select {
	case v2EventProcessSlots <- struct{}{}:
		h.connections++
		h.principals[principal]++
		return true
	default:
		return false
	}
}

func (h *v2EventHub) release(principal string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.connections--
	h.principals[principal]--
	if h.principals[principal] == 0 {
		delete(h.principals, principal)
	}
	<-v2EventProcessSlots
}

func (h *v2EventHub) publish(kind string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sequence++
	h.history[h.sequence%v2EventHistory] = kind
}

func (h *v2EventHub) cursor(principal string, sequence uint64) string {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], sequence)
	return base64.RawURLEncoding.EncodeToString(h.cipher.Seal(nil, nil, raw[:], []byte(principal)))
}

func (h *v2EventHub) replay(principal string, cursor string) []v2Event {
	if cursor == "" {
		h.mu.Lock()
		defer h.mu.Unlock()
		return []v2Event{{sequence: h.sequence}}
	}
	if len(cursor) == base64.RawURLEncoding.EncodedLen(8+h.cipher.Overhead()) {
		token, err := base64.RawURLEncoding.DecodeString(cursor)
		if err == nil {
			raw, err := h.cipher.Open(nil, nil, token, []byte(principal))
			if err == nil {
				events, latest := h.after(binary.BigEndian.Uint64(raw))
				if len(events) != 0 {
					return events
				}
				return []v2Event{{sequence: latest}}
			}
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return []v2Event{{sequence: h.sequence, kind: "resync"}}
}

func (h *v2EventHub) after(sequence uint64) ([]v2Event, uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	latest := h.sequence
	if sequence > latest || latest-sequence > v2EventHistory {
		return []v2Event{{sequence: latest, kind: "resync"}}, latest
	}
	var events []v2Event
	for current := latest; current > sequence; current-- {
		kind := h.history[current%v2EventHistory]
		if !slices.ContainsFunc(events, func(e v2Event) bool { return e.kind == kind }) {
			events = append(events, v2Event{sequence: current, kind: kind})
		}
	}
	slices.Reverse(events)
	return events, latest
}

func (h *v2EventHub) observe(ref *AccountRef) {
	// One stream samples each pool so adding readers cannot multiply store reads.
	if ref == nil || !h.observeMu.TryLock() {
		return
	}
	defer h.observeMu.Unlock()
	now := time.Now()
	if now.Sub(h.observedAt) < h.interval {
		return
	}
	generation := ref.Generation()
	diskVersion := h.diskVersion
	if ref.store.Dir != "" {
		if version, err := readAccountDiskGeneration(ref.store.StoreDir()); err == nil {
			diskVersion = version
		}
	}
	ref.usageStatusMu.Lock()
	usageAt := ref.usageStatusAt
	ref.usageStatusMu.Unlock()
	if !h.observedAt.IsZero() {
		if generation != h.generation || diskVersion != h.diskVersion {
			h.publish("accounts.changed")
			h.publish("models.changed")
		}
		if !usageAt.Equal(h.usageAt) {
			h.publish("usage.changed")
		}
	}
	h.generation, h.diskVersion, h.usageAt, h.observedAt = generation, diskVersion, usageAt, now
}

type v2EventAuthorizationKey struct{}

func withV2EventAuthorization(ctx context.Context, authorized func() bool) context.Context {
	return context.WithValue(ctx, v2EventAuthorizationKey{}, authorized)
}

func (s Server) notifyV2(_ *http.Request, kind, _ string) {
	if s.v2Events == nil {
		return
	}
	// Pool credentials can identify more than one caller.
	switch kind {
	case "accounts.changed", "models.changed", "usage.changed":
		s.v2Events.publish(kind)
	}
}

func (s Server) v2EventsHandler(w http.ResponseWriter, r *http.Request) {
	authorized, _ := r.Context().Value(v2EventAuthorizationKey{}).(func() bool)
	if authorized != nil && !authorized() {
		piError(w, "", http.StatusForbidden, "permission_error", "This endpoint requires pool access")
		return
	}
	h := s.v2Events
	principal := s.v2ReceiptPrincipal(r)
	if h == nil || s.Lifecycle.Draining() || !h.acquire(principal) {
		w.Header().Set("Retry-After", "5")
		piError(w, "", http.StatusServiceUnavailable, "events_unavailable", "Event stream unavailable")
		return
	}
	defer h.release(principal)

	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Time{}); err != nil {
		w.Header().Set("Retry-After", "5")
		piError(w, "", http.StatusServiceUnavailable, "events_unavailable", "Event stream unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "private, no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	h.observe(s.AccountRef)
	events := h.replay(principal, r.Header.Get("Last-Event-ID"))
	if !h.write(w, controller, principal, events, "retry: 2000\n") {
		return
	}
	sequence := events[len(events)-1].sequence
	ticker := time.NewTicker(h.interval)
	defer ticker.Stop()
	heartbeat := time.NewTicker(h.heartbeat)
	defer heartbeat.Stop()
	retired := s.Lifecycle.RetirementDone()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-retired:
			return
		case <-ticker.C:
			if s.Lifecycle.Draining() {
				return
			}
			h.observe(s.AccountRef)
			events, latest := h.after(sequence)
			sequence = latest
			if len(events) > 0 && ((authorized != nil && !authorized()) || !h.write(w, controller, principal, events, "")) {
				return
			}
		case <-heartbeat.C:
			if (authorized != nil && !authorized()) || !h.write(w, controller, principal, nil, ": heartbeat\n\n") {
				return
			}
		}
	}
}

func (h *v2EventHub) write(w http.ResponseWriter, controller *http.ResponseController, principal string, events []v2Event, prefix string) bool {
	var body strings.Builder
	body.WriteString(prefix)
	for _, e := range events {
		fmt.Fprintf(&body, "id: %s\n", h.cursor(principal, e.sequence))
		if e.kind != "" {
			fmt.Fprintf(&body, "event: %s\ndata: {}\n\n", e.kind)
		} else {
			body.WriteString(": connected\n\n")
		}
	}
	if controller.SetWriteDeadline(time.Now().Add(v2EventWriteTimeout)) != nil {
		return false
	}
	if _, err := io.WriteString(w, body.String()); err != nil || controller.Flush() != nil {
		return false
	}
	return controller.SetWriteDeadline(time.Time{}) == nil
}
