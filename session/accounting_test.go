package session

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAccountingSessionIsNotRoutingFallback(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"tool":{"session_id":"nested","model":"private"}}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", "one-shot")
	if id, _ := AccountingSession(r, 4096); id != "" || AccountingModel(r, 4096) != "" {
		t.Fatal("tool fields or idempotency key attributed as session")
	}
	r.Header.Del("Idempotency-Key")
	if ExtractID(r, 4096) != "nested" {
		t.Fatal("existing routing changed")
	}
	r.Header.Set("X-Subrouter-Session", "original:3")
	if id, _ := AccountingSession(r, 4096); id != "original:3" {
		t.Fatal("accounting lost the original ID")
	}
}
