package proxy

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/selectacct"
)

// Pause each selector after it has captured the same scheduler snapshot. This
// exposes pick-then-reserve races without timing-dependent goroutine scheduling
// or changing the scheduler's random generator. API keys have deterministic
// ordering, so live reservations are the only reason the second account wins.
type placementSnapshotBarrier struct {
	arrived chan struct{}
	release chan struct{}
}

func (b *placementSnapshotBarrier) Enabled(context.Context, slog.Level) bool { return true }
func (b *placementSnapshotBarrier) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "model quota pool matched" {
		b.arrived <- struct{}{}
		select {
		case <-b.release:
		case <-ctx.Done():
		}
	}
	return nil
}
func (b *placementSnapshotBarrier) WithAttrs([]slog.Attr) slog.Handler { return b }
func (b *placementSnapshotBarrier) WithGroup(string) slog.Handler      { return b }

func TestFreshPlacementReservesAtomicallyAcrossConcurrentSnapshots(t *testing.T) {
	synctest.Test(t, testFreshPlacementReservesAtomically)
}

func testFreshPlacementReservesAtomically(t *testing.T) {
	const placements = 50
	const model = "gemini-2.5-pro"
	candidates := []accounts.Account{
		{ID: "a", Provider: accounts.ProviderOpenRouter, AuthMode: accounts.AuthModeAPIKey, Token: "key-a"},
		{ID: "b", Provider: accounts.ProviderOpenRouter, AuthMode: accounts.AuthModeAPIKey, Token: "key-b"},
	}
	scores := make([]selectacct.Score, 0, len(candidates))
	for _, candidate := range candidates {
		score := selectacct.Score{AccountID: candidate.ID, Provider: candidate.Provider, Headroom: 1, ShortHeadroom: 1}
		score.ModelScores = map[string]selectacct.Score{selectacct.ModelKey(model): score}
		scores = append(scores, score)
	}
	ref := selectacct.NewSchedulerRef(selectacct.NewScheduler(scores))
	barrier := &placementSnapshotBarrier{arrived: make(chan struct{}, placements), release: make(chan struct{})}
	server := Server{
		Accounts: candidates, Sessions: newSessionStore(t), SchedulerRef: ref,
		Logger: slog.New(barrier), MaxBodyBytes: 1024,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	type result struct {
		account     accounts.Account
		reservation *selectacct.PlacementReservation
		err         error
	}
	results := make(chan result, placements)
	var wg sync.WaitGroup
	for i := range placements {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/openrouter/chat/completions", nil).WithContext(ctx)
			req.Header.Set("X-Subrouter-Model", model)
			var reservation *selectacct.PlacementReservation
			account, _, _, err := server.accountForSessionProviderWithOptions(accounts.ProviderOpenRouter, "pi", fmt.Sprintf("session-%d", i), req, accountSelectionOptions{
				placementReservation: &reservation,
			})
			results <- result{account: account, reservation: reservation, err: err}
		}()
	}
	for range placements {
		select {
		case <-barrier.arrived:
		case <-ctx.Done():
			close(barrier.release)
			wg.Wait()
			t.Fatal("concurrent selectors did not reach the snapshot barrier")
		}
	}
	close(barrier.release)
	wg.Wait()
	close(results)
	counts := map[string]int{}
	var reservations []*selectacct.PlacementReservation
	for result := range results {
		if result.err != nil {
			t.Errorf("select placement account: %v", result.err)
			continue
		}
		if result.reservation == nil {
			t.Error("fresh selection has no pending placement reservation")
		}
		counts[result.account.ID]++
		reservations = append(reservations, result.reservation)
	}
	defer func() {
		for _, reservation := range reservations {
			reservation.Release()
		}
	}()
	if counts["a"] != placements/2 || counts["b"] != placements/2 {
		t.Fatalf("concurrent placements used stale selection load: %v, want 25 on each account", counts)
	}
	for id, count := range counts {
		if got := ref.LiveDebits()[selectacct.ScoreKey(accounts.ProviderOpenRouter, id)]; got != count {
			t.Errorf("pending debits for %q = %d, want %d", id, got, count)
		}
	}
	for _, reservation := range reservations {
		reservation.Release()
	}
	if got := ref.LiveDebits(); len(got) != 0 {
		t.Fatalf("released placements left live debits: %v", got)
	}
}
