package accounting

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkJournalCommit(b *testing.B) {
	dir := b.TempDir()
	journal, err := OpenJournal(dir, JournalOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer journal.Close()
	const callsPerBatch = 20
	batch := benchmarkJournalEvents(callsPerBatch)
	for b.Loop() {
		if err := journal.Append(batch...); err != nil {
			b.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		b.Fatal(err)
	}
	var bytes int64
	for _, entry := range entries {
		if !isSegmentPart(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			b.Fatal(err)
		}
		bytes += info.Size()
	}
	b.ReportMetric(float64(bytes)/float64(b.N*callsPerBatch), "disk-B/call")
	b.ReportMetric(float64(b.N*callsPerBatch)/b.Elapsed().Seconds(), "call/s")
}

func BenchmarkJournalReplay(b *testing.B) {
	journal, err := OpenJournal(filepath.Join(b.TempDir(), "journal"), JournalOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer journal.Close()
	batch := benchmarkJournalEvents(20)
	for range 50 {
		if err := journal.Append(batch...); err != nil {
			b.Fatal(err)
		}
	}
	for b.Loop() {
		page, err := journal.Replay(b.Context(), ReplayQuery{PoolID: "default", After: 128, Limit: 500})
		if err != nil || len(page.Data) != 500 {
			b.Fatalf("replay returned %d records: %v", len(page.Data), err)
		}
	}
}

func benchmarkJournalEvents(count int) []Event {
	var events []Event
	start := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for i := range count {
		base := Event{
			Type: "request.started", PoolID: "default", ObservedAt: start,
			RequestID: fmt.Sprintf("req_%026d", i), KeyID: "inf_SFQT03JWPFAWRV5HN4K8RZVNK4",
			SessionRef:    "corr_v1.r6M6tBnb7Eg25C7EcwOrL9cSpYhz_kyg3av0Nh1Jd1I",
			SessionSource: "explicit_header", Protocol: "messages",
			RequestedModel: "claude-sonnet-4-6", Provider: "claude",
		}
		events = append(events, base)
		attempt := base
		attempt.Type = "attempt.started"
		attempt.AttemptID = fmt.Sprintf("att_%026d", i)
		attempt.Attempt = 1
		attempt.Model = base.RequestedModel
		attempt.AccountID = "a1b2c3d4"
		events = append(events, attempt)
		attempt.Type = "attempt.finished"
		attempt.Outcome = "success"
		attempt.Status = 200
		attempt.Usage = &Usage{Input: new(int64(24000)), Cached: new(int64(23800)), Output: new(int64(584))}
		if i%10 == 0 {
			failed := attempt
			failed.Status = 429
			failed.Outcome = "upstream_error"
			failed.Usage = nil
			retry := attempt
			retry.Type = "attempt.started"
			retry.Attempt = 2
			retry.Reason = "failover"
			retry.Outcome = ""
			retry.Status = 0
			retry.Usage = nil
			events = append(events, failed, retry)
			attempt.Attempt = 2
		}
		if i%10 == 1 {
			attempt.Outcome = "stream_interrupted"
			attempt.Usage = nil
		}
		events = append(events, attempt)
		counted := base
		counted.Type = "call.counted"
		counted.Model = attempt.Model
		counted.AccountID = attempt.AccountID
		counted.MissingUsage = attempt.Usage == nil
		counted.BucketStart = start
		counted.CountRule = "token_usage.requests.v1"
		end := base
		end.Type = "request.finished"
		end.Outcome = attempt.Outcome
		end.Counts = 1
		end.DurationMS = new(int64(3427))
		end.TTFBMS = new(int64(942))
		events = append(events, counted, end)
	}
	return events
}

func BenchmarkJournalMixed(b *testing.B) {
	dir := b.TempDir()
	writer, err := OpenJournal(dir, JournalOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer writer.Close()
	reader, err := OpenJournal(dir, JournalOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer reader.Close()
	batch := benchmarkJournalEvents(20)
	for range 10 {
		if err := writer.Append(batch...); err != nil {
			b.Fatal(err)
		}
	}
	stop := make(chan struct{})
	writerResult := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				writerResult <- nil
				return
			default:
			}
			if err := writer.Append(batch...); err != nil {
				writerResult <- err
				return
			}
		}
	}()
	var maxHold time.Duration
	query := ReplayQuery{PoolID: "default", After: 128, Limit: 500, MaxBytes: 1 << 20}
	for b.Loop() {
		lock, err := lockJournal(b.Context(), dir)
		if err != nil {
			close(stop)
			<-writerResult
			b.Fatal(err)
		}
		locked := time.Now()
		page, records, scanned, err := reader.snapshotReplay(b.Context(), query)
		closeErr := lock.Close()
		maxHold = max(maxHold, time.Since(locked))
		if err == nil && closeErr == nil {
			err = decodeReplayWindow(b.Context(), query, &page, records, scanned)
		}
		if err != nil || closeErr != nil || len(page.Data) != 500 {
			close(stop)
			<-writerResult
			b.Fatalf("mixed replay returned %d records: %v, %v", len(page.Data), err, closeErr)
		}
	}
	close(stop)
	if err := <-writerResult; err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(maxHold.Nanoseconds())/1e6, "max-read-lock-ms")
}
