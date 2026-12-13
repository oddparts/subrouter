package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/session"
)

func TestV2UsageReportsFilterAndHideLedgerLabels(t *testing.T) {
	hour := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	recorder := NewTokenUsageRecorder("", nil)
	now := hour
	recorder.now = func() time.Time { return now }
	account := accounts.Account{ID: "private@example.test", Provider: accounts.ProviderCodex}
	recorder.recordTurn("codex", account.ID, "gpt-test", "private-device", tokenUsage{InputTokens: 12}, true,
		tokenUsageTurn{ttfb: 500 * time.Millisecond, ttfbOK: true})
	recorder.Record("codex", account.ID, "gpt-test", "second-device", tokenUsage{}, false)
	recorder.Record("codex", account.ID, "gpt-other", "private-device", tokenUsage{InputTokens: 20}, true)
	now = hour.Add(time.Hour)
	recorder.Record("codex", account.ID, "gpt-test", "private-device", tokenUsage{InputTokens: 33}, true)

	ids := newV2Identities("")
	id, err := ids.id(account)
	if err != nil {
		t.Fatal(err)
	}
	handler := Server{
		Accounts: []accounts.Account{account}, TokenUsage: recorder, AdminToken: "test-admin", v2IDs: ids,
	}.Handler()
	query := url.Values{
		"from": {hour.Format(time.RFC3339)}, "to": {hour.Add(time.Hour).Format(time.RFC3339)},
		"account_id": {id}, "model": {"gpt-test"}, "pool": {"codex"},
	}
	for _, route := range []string{"tokens", "devices"} {
		res := v2ReportRequest(handler, http.MethodGet, "/api/v2/usage/"+route+"?"+query.Encode())
		if res.Code != http.StatusOK {
			t.Fatalf("%s status = %d, body = %s", route, res.Code, res.Body)
		}
		for _, private := range []string{account.ID, "private-device", "second-device", "ttfb_ms_"} {
			if strings.Contains(res.Body.String(), private) {
				t.Fatalf("%s exposed a private label", route)
			}
		}
		var page struct {
			Data []struct {
				AccountID            string  `json:"account_id"`
				DeviceID             string  `json:"device_id"`
				InputTokens          int64   `json:"input_tokens"`
				RequestsWithoutUsage int64   `json:"requests_without_usage"`
				TTFBSecondsMax       float64 `json:"ttfb_seconds_max"`
			} `json:"data"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		input, missing := int64(0), int64(0)
		for _, row := range page.Data {
			if row.AccountID != id || (route == "devices" && row.DeviceID == "") {
				t.Fatalf("%s row = %+v", route, row)
			}
			input += row.InputTokens
			missing += row.RequestsWithoutUsage
		}
		if input != 12 || missing != 1 {
			t.Fatalf("%s counts = %d input, %d missing", route, input, missing)
		}
		wantRows := 1
		if route == "devices" {
			wantRows = 2
		}
		if len(page.Data) != wantRows {
			t.Fatalf("%s returned %d rows, want %d", route, len(page.Data), wantRows)
		}
		if route == "tokens" && page.Data[0].TTFBSecondsMax != 0.5 {
			t.Fatalf("TTFB maximum = %g seconds, want 0.5", page.Data[0].TTFBSecondsMax)
		}
	}
}

func TestV2CostReportsUseSourceAndHalfOpenRange(t *testing.T) {
	hour := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	dir := t.TempDir()
	bedrock := &BedrockConfig{CostLogPath: filepath.Join(dir, "bedrock.jsonl")}
	azure := &AzureCodexConfig{CostLogPath: filepath.Join(dir, "azure.jsonl")}
	appendBedrockCostRecord(bedrock.CostLogPath, bedrockCostRecord{
		Timestamp: hour.Format(time.RFC3339), Model: "us.anthropic.claude-test", CostUSD: 2.5,
	})
	appendBedrockCostRecord(bedrock.CostLogPath, bedrockCostRecord{
		Timestamp: hour.Format(time.RFC3339), Model: "us.anthropic.claude-test", Status: http.StatusTooManyRequests,
	})
	appendAzureCodexCostRecord(azure.CostLogPath, azureCodexCostRecord{
		Timestamp: hour.Add(20 * time.Minute).Format(time.RFC3339), Model: "gpt-test", Endpoint: "private-endpoint", CostUSD: 1.25,
	})
	appendAzureCodexCostRecord(azure.CostLogPath, azureCodexCostRecord{
		Timestamp: hour.Add(time.Hour).Format(time.RFC3339), Model: "gpt-test", CostUSD: 120,
	})
	handler := Server{Bedrock: bedrock, AzureCodex: azure, AdminToken: "test-admin"}.Handler()
	query := url.Values{
		"from": {hour.Format(time.RFC3339)}, "to": {hour.Add(time.Hour).Format(time.RFC3339)},
	}
	for _, pool := range []string{"", "azure-codex"} {
		query.Set("pool", pool)
		res := v2ReportRequest(handler, http.MethodGet, "/api/v2/usage/costs?"+query.Encode())
		if res.Code != http.StatusOK || strings.Contains(res.Body.String(), "private-endpoint") {
			t.Fatalf("status = %d, body = %s", res.Code, res.Body)
		}
		var page struct {
			Data []struct {
				Amount    *float64 `json:"amount"`
				Kind      string   `json:"kind"`
				Source    string   `json:"source"`
				Unit      string   `json:"unit"`
				Throttled int      `json:"throttled"`
			} `json:"data"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		var total float64
		var missing int
		for _, row := range page.Data {
			if row.Source != "price_schedule" || row.Unit != "usd" {
				t.Fatalf("unexpected cost dimensions %+v", row)
			}
			if row.Amount == nil && row.Kind == "unknown" && row.Throttled == 1 {
				missing++
				continue
			}
			if row.Amount == nil || row.Kind != "estimated" {
				t.Fatalf("unexpected cost measurement %+v", row)
			}
			total += *row.Amount
		}
		want := 3.75
		if pool != "" {
			want = 1.25
		}
		if total != want {
			t.Fatalf("pool %q cost = %v, want %v", pool, total, want)
		}
		if (pool == "" && missing != 1) || (pool != "" && missing != 0) {
			t.Fatalf("pool %q unknown measurements = %d", pool, missing)
		}
	}
}

func TestV2SessionsOpaqueAssignmentAndExactDelete(t *testing.T) {
	store, err := session.NewStore(filepath.Join(t.TempDir(), "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	account := accounts.Account{ID: "private@example.test", Provider: accounts.ProviderCodex}
	sessionID := "known-session/part/"
	if _, err := store.Put("codex", sessionID, account.ID, "user@example.test"); err != nil {
		t.Fatal(err)
	}
	handler := Server{Accounts: []accounts.Account{account}, Sessions: store, AdminToken: "test-admin"}.Handler()
	list := v2ReportRequest(handler, http.MethodGet, "/api/v2/sessions?agent=codex")
	if list.Code != http.StatusOK {
		t.Fatalf("list status = %d, body = %s", list.Code, list.Body)
	}
	for _, private := range []string{sessionID, account.ID, "user@example.test"} {
		if strings.Contains(list.Body.String(), private) {
			t.Fatal("list exposed a private field")
		}
	}
	var page struct {
		Data []struct {
			SessionID string     `json:"session_id"`
			AccountID string     `json:"account_id"`
			LastUsed  *time.Time `json:"last_used_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Data) != 1 || page.Data[0].SessionID == "" || page.Data[0].AccountID == "" || page.Data[0].LastUsed == nil {
		t.Fatalf("unexpected assignment %+v", page)
	}
	exact := v2ReportRequest(handler, http.MethodGet, "/api/v2/sessions/codex/"+url.PathEscape(sessionID))
	if exact.Code != http.StatusOK || !strings.Contains(exact.Body.String(), page.Data[0].SessionID) {
		t.Fatalf("lookup status = %d, body = %s", exact.Code, exact.Body)
	}
	deleted := v2ReportRequest(handler, http.MethodDelete, "/api/v2/admin/sessions/codex/"+page.Data[0].SessionID)
	if deleted.Code != http.StatusOK {
		t.Fatalf("delete status = %d, body = %s", deleted.Code, deleted.Body)
	}
	if _, found := store.Get("codex", sessionID); found {
		t.Fatal("session assignment survived deletion")
	}
}

func v2ReportRequest(h http.Handler, method, path string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, "http://subrouter.test"+path, nil)
	request.Header.Set("Authorization", "Bearer test-admin")
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	return response
}

func TestV2ReportReferencesSurviveReopenAndStayInScope(t *testing.T) {
	dir := t.TempDir()
	first, err := newV2Identities(dir).reportReference("dev_", "same-device")
	if err != nil {
		t.Fatal(err)
	}
	second, err := newV2Identities(dir).reportReference("dev_", "same-device")
	if err != nil {
		t.Fatal(err)
	}
	other, err := newV2Identities(t.TempDir()).reportReference("dev_", "same-device")
	if err != nil {
		t.Fatal(err)
	}
	if first != second || first == other {
		t.Fatal("references changed after reopening or crossed an identity scope")
	}
}
