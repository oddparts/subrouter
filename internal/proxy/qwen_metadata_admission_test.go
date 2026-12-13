package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

func TestQwenTokenCatalogDuringInferencePause(t *testing.T) {
	var lists, sends atomic.Int32
	up := newCCFakeUpstream(t, map[string]http.HandlerFunc{
		"/v1/models": func(w http.ResponseWriter, r *http.Request) {
			lists.Add(1)
			jsonHandler(`{"data":[{"id":"qwen4-max"}]}`)(w, r)
		},
		"/v1/chat/completions": func(w http.ResponseWriter, r *http.Request) { sends.Add(1) },
	})
	a := accounts.Account{ID: "qwen-token:plan", Provider: accounts.ProviderQwenToken, AuthMode: accounts.AuthModeAPIKey, Token: "fixture"}
	scheduler := selectacct.NewSchedulerRef(selectacct.NewScheduler(nil))
	limit := newAdmissionControl()
	until := time.Now().Add(time.Hour)
	scheduler.MarkExhaustedUntil(a.Provider, a.ID, "", until)
	limit.pause(admissionKeyFor(a.Provider, a.ID, ""), until)
	h := Server{Accounts: []accounts.Account{a}, Sessions: newSessionStore(t), SchedulerRef: scheduler,
		QwenTokenUpstream: up.url(t, "/v1"), admission: limit}.Handler()
	for _, path := range []string{"models", "p/qwen-token/models"} {
		w := piRequest(h, path, "")
		var result struct {
			Data    []piModel
			Partial bool
		}
		if json.Unmarshal(w.Body.Bytes(), &result) != nil || w.Code != 200 || result.Partial || len(result.Data) != 1 || result.Data[0].ID != "qwen4-max" {
			t.Fatalf("%s: status %d, partial %t, models %d", path, w.Code, result.Partial, len(result.Data))
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/qwen-token/v1/chat/completions", strings.NewReader(`{"model":"qwen4-max","messages":[]}`)))
	if w.Code != 503 || sends.Load() != 0 || lists.Load() != 2 {
		t.Fatalf("status %d, sends %d, lists %d", w.Code, sends.Load(), lists.Load())
	}
	limit.pause(admissionKeyFor(a.Provider, a.ID, "catalog"), until)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/qwen-token/v1/models", nil))
	if w.Code != 503 || w.Header().Get(subrouterReasonHeader) != admissionReasonPaused || lists.Load() != 2 {
		t.Fatal("catalog pause was ignored")
	}
}
