package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounting"
)

func TestV2AccountingFeedReplay(t *testing.T) {
	dir := t.TempDir()
	journal, handler := openAccountingFeedFixture(t, dir, accounting.JournalOptions{})
	read := func(query string) accountingFeedPage {
		t.Helper()
		w := accountingFeedFixtureGet(handler, query)
		var page accountingFeedPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK {
			t.Fatalf("accounting page status %d, decode error %v", w.Code, err)
		}
		return page
	}
	tail := read("")
	if tail.Data == nil || len(tail.Data) != 0 || tail.NextCursor == nil || tail.EarliestAvailableAt != nil {
		t.Fatal("empty tail has no resumable cursor or does not report empty history")
	}
	for _, event := range []accounting.Event{
		{PoolID: "default", Type: "request.started", RequestID: "request-1"},
		{PoolID: "tenant/isolated", Type: "request.started", RequestID: "other-pool"},
		{PoolID: "default", Type: "request.started", RequestID: "request-2"},
		{PoolID: "default", Type: "request.started", RequestID: "request-3"},
	} {
		if err := journal.Append(event); err != nil {
			t.Fatal(err)
		}
	}
	all := read("cursor=" + *tail.NextCursor)
	if len(all.Data) != 3 || all.NextCursor == nil || all.EarliestAvailableAt == nil {
		t.Fatalf("tail replay returned %d events", len(all.Data))
	}
	for _, event := range all.Data {
		if event.PoolID != "default" {
			t.Fatal("tail returned another pool's event")
		}
	}
	from, to := all.Data[1].CommittedAt, all.Data[2].CommittedAt
	query := url.Values{"from": {from.Format(time.RFC3339Nano)}, "to": {to.Format(time.RFC3339Nano)}}
	filtered := read(query.Encode())
	if len(filtered.Data) != 1 || filtered.Data[0].ID != all.Data[1].ID || filtered.NextCursor != nil {
		t.Fatal("commit-time range should include from and exclude to")
	}

	query = url.Values{"to": {time.Now().Add(time.Hour).Format(time.RFC3339Nano)}, "limit": {"1"}}
	first := read(query.Encode())
	if len(first.Data) != 1 || first.Data[0].ID != all.Data[0].ID || first.NextCursor == nil || first.Through == nil {
		t.Fatal("missing first bounded page")
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	journal, handler = openAccountingFeedFixture(t, dir, accounting.JournalOptions{})
	if err := journal.Append(accounting.Event{PoolID: "default", Type: "request.started", RequestID: "appended-after-read"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		next := read("cursor=" + *first.NextCursor)
		if len(next.Data) != 2 || next.Data[0].ID != all.Data[1].ID || next.Data[1].ID != all.Data[2].ID || next.Through == nil || *next.Through != *first.Through || next.NextCursor != nil {
			t.Fatal("resumed bounded read changed after restart and append")
		}
	}
	latest := read("cursor=" + *all.NextCursor)
	if len(latest.Data) != 1 || latest.Data[0].RequestID != "appended-after-read" || latest.NextCursor == nil {
		t.Fatal("resumed tail did not follow the commit after the bounded read")
	}
}

func TestV2AccountingFeedBounds(t *testing.T) {
	dir := t.TempDir()
	journal, handler := openAccountingFeedFixture(t, dir, accounting.JournalOptions{})
	for _, query := range []string{"limit=0", "limit=501", "limit=1&limit=2", "from=bad", "from=9999-12-31T23:59:59-01:00", "cursor=bad"} {
		if w := accountingFeedFixtureGet(handler, query); w.Code != http.StatusBadRequest {
			t.Errorf("invalid query %q returned %d", query, w.Code)
		}
	}

	identity := journal.Identity()
	old := accountingFeedCursor{Version: 1, SourceID: identity.SourceID, Epoch: "old-epoch", PoolID: "default", Scope: "operator"}
	value, err := old.encode(identity.CursorKey)
	if err != nil {
		t.Fatal(err)
	}
	w := accountingFeedFixtureGet(handler, "cursor="+value)
	var expired struct {
		Reason string `json:"gap_reason"`
		First  uint64 `json:"earliest_available_position"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &expired); err != nil || w.Code != http.StatusGone || expired.Reason != "epoch_replaced" || expired.First == 0 {
		t.Fatalf("replaced epoch returned %d, gap reason %q, position %d", w.Code, expired.Reason, expired.First)
	}

	events := make([]accounting.Event, 48)
	for i := range events {
		events[i] = accounting.Event{PoolID: "default", Type: "request.started", Model: strings.Repeat("m", 24<<10)}
	}
	if err := journal.Append(events...); err != nil {
		t.Fatal(err)
	}
	journal.MarkGap("default", time.Now(), "queue_full")
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	journal, handler = openAccountingFeedFixture(t, dir, accounting.JournalOptions{})
	w = accountingFeedFixtureGet(handler, "limit=500")
	var page accountingFeedPage
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK || w.Body.Len() > accountingPageMaxBytes || len(page.Data) == 0 || len(page.Data) >= len(events) || page.NextCursor == nil || page.Through == nil {
		t.Fatalf("page bound returned %d, %d bytes, %d events", w.Code, w.Body.Len(), len(page.Data))
	}
	if page.Complete || len(page.Gaps) != 1 || page.Gaps[0].Reason != "queue_full" {
		t.Fatal("accounting feed omitted known coverage gap")
	}
	w = accountingFeedFixtureGet(handler, "cursor="+*page.NextCursor+"&from=2025-01-01T00:00:00Z")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("changing signed filters returned %d", w.Code)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	_, handler = openAccountingFeedFixture(t, dir, accounting.JournalOptions{Retention: time.Nanosecond})
	w = accountingFeedFixtureGet(handler, "cursor="+*page.NextCursor)
	if err := json.Unmarshal(w.Body.Bytes(), &expired); err != nil || w.Code != http.StatusGone || expired.Reason != "history_expired" || expired.First <= *page.Through {
		t.Fatalf("expired cursor returned %d, gap reason %q, position %d", w.Code, expired.Reason, expired.First)
	}
}

func TestV2AccountingExportMetadata(t *testing.T) {
	dir := t.TempDir()
	journal, _ := openAccountingFeedFixture(t, dir, accounting.JournalOptions{})
	if err := journal.Append(
		accounting.Event{PoolID: "tenant/isolated", Type: "request.started"},
		accounting.Event{PoolID: "default", Type: "request.started"},
	); err != nil {
		t.Fatal(err)
	}
	journal.MarkGap("default", time.Now(), "queue_full")
	journal.MarkGap("tenant/isolated", time.Now(), "commit_failed")
	journal.MarkGap("", time.Now(), "producer_loss")
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	journal, handler := openAccountingFeedFixture(t, dir, accounting.JournalOptions{})
	read := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v2/usage/events?"+query, nil)
		req.Header.Set("Authorization", "Bearer exporter-fixture")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	w := read("")
	var page accountingFeedPage
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK || len(page.Data) != 1 || page.Data[0].PoolID != "default" || page.NextCursor == nil {
		t.Fatalf("export returned %d with %d events", w.Code, len(page.Data))
	}
	if page.Through != nil || page.EarliestAvailableAt != nil || len(page.Gaps) != 2 {
		t.Fatal("export exposed global metadata or returned the wrong gaps")
	}
	for _, gap := range page.Gaps {
		if gap.LastDurablePosition != nil {
			t.Fatal("export exposed the installation-wide gap position")
		}
		switch gap.Reason {
		case "queue_full":
			if gap.From == nil || gap.To == nil || gap.Dropped == nil {
				t.Fatal("export omitted its pool's gap details")
			}
		case "producer_loss":
			if gap.From != nil || gap.To != nil || gap.Dropped != nil {
				t.Fatal("export exposed details of an installation-wide gap")
			}
		default:
			t.Errorf("export returned another pool's gap %q", gap.Reason)
		}
	}
	raw, err := base64.RawURLEncoding.DecodeString(*page.NextCursor)
	if err != nil || bytes.Contains(raw, []byte(`"after"`)) {
		t.Fatal("export cursor exposed the installation-wide position")
	}
	if w := read("cursor=" + *page.NextCursor); w.Code != http.StatusOK {
		t.Fatalf("resuming an export cursor returned %d", w.Code)
	}
	raw[len(raw)-1] ^= 1
	if w := read("cursor=" + base64.RawURLEncoding.EncodeToString(raw)); w.Code != http.StatusBadRequest {
		t.Fatalf("tampered export cursor returned %d", w.Code)
	}
	identity := journal.Identity()
	old := accountingFeedCursor{Version: 1, SourceID: identity.SourceID, Epoch: "old-epoch", PoolID: "default", Scope: "export"}
	value, err := old.encode(identity.CursorKey)
	if err != nil {
		t.Fatal(err)
	}
	w = read("cursor=" + value)
	var expired struct {
		Reason              string     `json:"gap_reason"`
		EarliestPosition    *uint64    `json:"earliest_available_position"`
		EarliestAvailableAt *time.Time `json:"earliest_available_at"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &expired); err != nil || w.Code != http.StatusGone || expired.Reason != "epoch_replaced" || expired.EarliestPosition != nil || expired.EarliestAvailableAt != nil {
		t.Fatalf("expired export returned %d, gap reason %q, position present %t", w.Code, expired.Reason, expired.EarliestPosition != nil)
	}
}

func openAccountingFeedFixture(t *testing.T, dir string, opts accounting.JournalOptions) (*accounting.Journal, http.Handler) {
	t.Helper()
	journal, err := accounting.OpenJournal(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := journal.Close(); err != nil {
			t.Error(err)
		}
	})
	return journal, Server{
		Accounting: &accounting.Recorder{Journal: journal},
		AdminToken: "operator-fixture", AccountingExportToken: "exporter-fixture",
	}.Handler()
}

func accountingFeedFixtureGet(handler http.Handler, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v2/usage/events?"+query, nil)
	req.Header.Set("Authorization", "Bearer operator-fixture")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}
