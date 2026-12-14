package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounting"
	"oddparts.dev/subrouter/internal/tenant"
)

func TestTenantAccountingScopeAndTokenUsageLifecycle(t *testing.T) {
	registry := tenant.NewRegistry(t.TempDir())
	created, key, err := registry.Create("attribution")
	if err != nil {
		t.Fatal(err)
	}
	writeTenantAPIKeyAccount(t, registry, created.ID, "apikey:console", "sk-tenant-only")

	journal, err := accounting.OpenJournal(t.TempDir(), accounting.JournalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	recorder := accounting.NewRecorder(journal)
	t.Cleanup(func() { _ = recorder.Close() })
	upstream, _ := url.Parse("https://provider.invalid")
	base := Server{
		APIUpstream: upstream, Accounting: recorder, TokenUsage: NewTokenUsageRecorder(""),
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Bearer sk-tenant-only" || r.Header.Get("X-Api-Key") != "" {
				t.Error("tenant credential was not isolated from upstream authorization")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"response-fixture","usage":{"input_tokens":3,"output_tokens":2}}`)),
			}, nil
		}),
	}
	multi := &MultiTenant{Base: base, Registry: registry}
	handler := multi.Handler(base.Handler())
	request := httptest.NewRequest(http.MethodPost, "/t/"+key+"/v1/responses", strings.NewReader(`{"model":"test-model","input":"hello"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("tenant inference status=%d", response.Code)
	}
	headerRequest := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"test-model","input":"hello"}`))
	headerRequest.Header.Set("Authorization", "Bearer "+key)
	headerRequest.Header.Set("Content-Type", "application/json")
	headerResponse := httptest.NewRecorder()
	handler.ServeHTTP(headerResponse, headerRequest)
	if headerResponse.Code != http.StatusOK {
		t.Fatalf("header-routed tenant inference status=%d", headerResponse.Code)
	}

	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	publicKeyID := created.Keys[0].Reference(created.ID)
	page, err := journal.Replay(context.Background(), accounting.ReplayQuery{PoolID: "tenant/" + created.ID})
	if err != nil {
		t.Fatal(err)
	}
	foundScopedRequests := 0
	for _, event := range page.Data {
		if event.Type == "request.started" {
			if event.PoolID == "tenant/"+created.ID && event.KeyID == publicKeyID {
				foundScopedRequests++
			}
		}
	}
	if foundScopedRequests != 2 {
		t.Fatal("tenant routes did not carry the pool and stable public key ID")
	}

	multi.mu.Lock()
	worker := multi.servers[created.ID]
	multi.mu.Unlock()
	if worker == nil || worker.TokenUsage == nil || worker.TokenUsage == base.TokenUsage {
		t.Fatal("tenant worker did not receive an isolated token usage recorder")
	}
	other, _, err := registry.Create("other-ledger")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := multi.handlerFor(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	multi.mu.Lock()
	otherWorker := multi.servers[other.ID]
	multi.mu.Unlock()
	if otherWorker == nil || otherWorker.TokenUsage == nil || worker.TokenUsage.path == otherWorker.TokenUsage.path {
		t.Fatal("tenant workers share a token usage ledger")
	}
	usagePath := filepath.Join(registry.Dir(created.ID), "token-usage.jsonl")
	worker.TokenUsage.Record("codex", "account", "test-model", "test-client", tokenUsage{}, false)
	if err := multi.CloseTranscripts(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(usagePath); err != nil {
		t.Fatalf("tenant token usage was not flushed on shutdown: %v", err)
	}
	restarted := NewTokenUsageRecorder(usagePath)
	rows, err := restarted.Rows(time.Now().Add(-time.Hour))
	if err != nil || len(rows) == 0 {
		t.Fatalf("restarted tenant ledger rows=%d err=%v", len(rows), err)
	}

	if _, err := registry.RetireExternal(created.ID); err != nil {
		t.Fatal(err)
	}
	useLock, err := registry.AcquireExclusiveUse(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := multi.deleteRetiredTenant(created.ID); err != nil {
		useLock.Close()
		t.Fatal(err)
	}
	if err := useLock.Close(); err != nil {
		t.Fatal(err)
	}
	multi.mu.Lock()
	_, loopExists := multi.usageLoops[created.ID]
	multi.mu.Unlock()
	if loopExists {
		t.Fatal("tenant token usage flush loop survived tenant deletion")
	}
	worker.TokenUsage.Record("codex", "account", "test-model", "test-client", tokenUsage{}, false)
	if err := worker.TokenUsage.Flush(); err == nil {
		t.Fatal("flush after tenant deletion unexpectedly succeeded")
	}
	if _, err := os.Stat(registry.Dir(created.ID)); !os.IsNotExist(err) {
		t.Fatalf("stale tenant flush recreated deleted state: %v", err)
	}
}

func TestTokenUsageLedgerSerializesTenantWorkerGenerationsAndReaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tenant", "token-usage.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	first := NewTokenUsageRecorder(path)
	second := NewTokenUsageRecorder(path)
	readErrs := make(chan error, 1)
	stopReader := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			select {
			case <-stopReader:
				return
			default:
				if _, err := first.Rows(time.Now().Add(-time.Hour)); err != nil {
					select {
					case readErrs <- err:
					default:
					}
					return
				}
			}
		}
	}()

	var writers sync.WaitGroup
	for _, recorder := range []*TokenUsageRecorder{first, second} {
		writers.Add(1)
		go func(recorder *TokenUsageRecorder) {
			defer writers.Done()
			for i := 0; i < 50; i++ {
				recorder.Record("codex", "account", "model", "client", tokenUsage{}, false)
				if err := recorder.Flush(); err != nil {
					select {
					case readErrs <- err:
					default:
					}
					return
				}
			}
		}(recorder)
	}
	writers.Wait()
	close(stopReader)
	<-readerDone
	select {
	case <-readErrs:
		t.Fatal("concurrent token usage ledger access failed")
	default:
	}

	reloaded := NewTokenUsageRecorder(path)
	rows, err := reloaded.Rows(time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal("reloading token usage ledger failed")
	}
	var requests int64
	for _, row := range rows {
		requests += row.Requests
	}
	if requests != 100 {
		t.Fatalf("combined tenant ledger counted %d requests", requests)
	}
}
