package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func v2BillingTestRequest(s Server, method, path, accountID, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v2/admin/"+path, strings.NewReader(body))
	req.SetPathValue("id", accountID)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.v2Billing(w, req)
	return w
}

func TestV2BillingAbsoluteCredit(t *testing.T) {
	a := accounts.Account{ID: "claude:private", Provider: accounts.ProviderClaude, AuthMode: accounts.AuthModeAPIKey}
	s := Server{Accounts: []accounts.Account{a}, v2IDs: newV2Identities(""), claudeCosts: newClaudeCostStore(filepath.Join(t.TempDir(), "cost.json"))}
	id, err := s.v2IDs.id(a)
	if err != nil {
		t.Fatal(err)
	}
	path := "accounts/" + id + "/credit"
	expires := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Second).Format(time.RFC3339)
	for _, tc := range []struct {
		body         string
		grant, spent float64
	}{
		{`{"grant_usd":123.45,"expires_at":"` + expires + `","spent_usd":42}`, 123.45, 42},
		{`{"grant_usd":0,"expires_at":"` + expires + `"}`, 0, 42},
		{`{"grant_usd":0,"expires_at":"` + expires + `","spent_usd":1e308}`, 0, 1e308},
	} {
		w := v2BillingTestRequest(s, http.MethodPut, path, id, tc.body)
		if w.Code != http.StatusOK {
			t.Fatalf("PUT status = %d, body = %s", w.Code, w.Body.String())
		}
		w = v2BillingTestRequest(s, http.MethodGet, path, id, "")
		var got ClaudeCreditStatus
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK ||
			got.GrantUSD != tc.grant || got.SpentUSD != tc.spent || got.ExpiresAt.Format(time.RFC3339) != expires || got.SpentSource != "gateway_estimate" {
			t.Fatalf("GET status = %d, body = %s, err = %v", w.Code, w.Body.String(), err)
		}
		if strings.Contains(w.Body.String(), a.ID) {
			t.Fatal("credit disclosed a private account ID")
		}
	}
	w := v2BillingTestRequest(s, http.MethodPut, path, id, `{"expires_at":"`+expires+`"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing grant status = %d, want 400", w.Code)
	}
	if err := os.Mkdir(s.claudeCosts.path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	w = v2BillingTestRequest(s, http.MethodPut, path, id, `{"grant_usd":100,"expires_at":"`+expires+`"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("failed write status = %d, want 500", w.Code)
	}
	w = v2BillingTestRequest(s, http.MethodGet, path, id, "")
	var got ClaudeCreditStatus
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.GrantUSD != 0 || got.SpentUSD != 1e308 {
		t.Fatalf("failed write changed visible credit: %s", w.Body.String())
	}
}

func TestV2BillingResetSelectionAndMinimumWait(t *testing.T) {
	const private = "private@example.com"
	s, consumed := fakeResetUpstream(t, map[string]resetFixture{
		private: {used: 100, wait: 3600, expires: 24 * time.Hour},
	})
	if _, err := s.AccountRef.Reload(); err != nil {
		t.Fatal(err)
	}
	s.v2IDs = newV2Identities("")
	id, err := s.v2IDs.id(accounts.Account{ID: private, Provider: accounts.ProviderCodex})
	if err != nil {
		t.Fatal(err)
	}

	w := v2BillingTestRequest(s, http.MethodGet, "reset-credits", "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), id) || strings.Contains(w.Body.String(), private) {
		t.Fatalf("credit listing status = %d, body = %s", w.Code, w.Body.String())
	}
	for _, tc := range []struct {
		body     string
		code     int
		count    int
		eligible bool
	}{
		{`{"selection":"all"}`, http.StatusBadRequest, 0, false},
		{`{"selection":"best","dry_run":true}`, http.StatusOK, 0, true},
		{`{"account_id":"` + id + `","dry_run":true,"min_wait_seconds":7200}`, http.StatusOK, 0, false},
		{`{"account_id":"` + id + `","dry_run":false,"min_wait_seconds":7200}`, http.StatusOK, 0, false},
		{`{"account_id":"` + id + `","dry_run":false,"min_wait_seconds":300}`, http.StatusOK, 1, true},
	} {
		w = v2BillingTestRequest(s, http.MethodPost, "quota-resets", "", tc.body)
		if w.Code != tc.code || consumed()[private] != tc.count || strings.Contains(w.Body.String(), private) {
			t.Fatalf("reset status = %d, consumed = %d, body = %s", w.Code, consumed()[private], w.Body.String())
		}
		if w.Code == http.StatusOK {
			var payload struct {
				Results []v2ResetResult `json:"results"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil || len(payload.Results) != 1 ||
				payload.Results[0].AccountID != id || payload.Results[0].Eligible != tc.eligible ||
				payload.Results[0].Reset != (tc.count > 0) {
				t.Fatalf("unexpected reset result for %s: %s", tc.body, w.Body.String())
			}
		}
	}
}

func TestV2BillingUncertainResetStopsSweep(t *testing.T) {
	const private = "private@example.com"
	s, consumed := fakeResetUpstream(t, map[string]resetFixture{
		private:             {used: 100, wait: 7200, expires: 24 * time.Hour},
		"other@example.com": {used: 100, wait: 3600, expires: 24 * time.Hour},
	})
	s.v2IDs = newV2Identities("")
	upstream := s.AccountRef.client.Transport
	s.AccountRef.client.Transport = proxyRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := upstream.RoundTrip(r)
		if err == nil && strings.HasSuffix(r.URL.Path, "/consume") {
			_ = resp.Body.Close()
			return nil, errors.New("lost response for " + private)
		}
		return resp, err
	})

	const key = "test-billing-admin"
	s.AdminToken = key
	handler := s.Handler()
	reset := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, v2Base+"/admin/quota-resets", strings.NewReader(`{"selection":"all","dry_run":false}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "test-uncertain-reset")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	w := reset()
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "operation_uncertain") ||
		strings.Contains(w.Body.String(), private) || len(consumed()) != 1 || consumed()[private] != 1 {
		t.Fatalf("status = %d, consumed = %v, body = %s", w.Code, consumed(), w.Body.String())
	}
	w = reset()
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "operation_replayed") ||
		len(consumed()) != 1 || consumed()[private] != 1 {
		t.Fatalf("replay status = %d, consumed = %v, body = %s", w.Code, consumed(), w.Body.String())
	}
}
