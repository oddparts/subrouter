package accounting

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func openTestJournal(t *testing.T, dir string, opts JournalOptions) *Journal {
	t.Helper()
	journal, err := OpenJournal(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := journal.Close(); err != nil {
			t.Error(err)
		}
	})
	return journal
}

func testJournalEvent(pool, request string) Event {
	return Event{PoolID: pool, Type: "request.started", RequestID: request}
}

func requireJournalAppend(t *testing.T, j *Journal, events ...Event) {
	t.Helper()
	if err := j.Append(events...); err != nil {
		t.Fatal(err)
	}
}

func requireJournalPage(t *testing.T, j *Journal, query ReplayQuery) ReplayPage {
	t.Helper()
	page, err := j.Replay(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestJournalReplayAcrossWriters(t *testing.T) {
	dir := t.TempDir()
	old := openTestJournal(t, dir, JournalOptions{})
	requireJournalAppend(t, old, testJournalEvent("a", "first"), testJournalEvent("b", "other"))
	active := openTestJournal(t, dir, JournalOptions{})
	identity := active.Identity()
	if original := old.Identity(); original.SourceID != identity.SourceID || original.Epoch != identity.Epoch ||
		!bytes.Equal(original.CursorKey, identity.CursorKey) || len(identity.CursorKey) != 32 {
		t.Fatal("identity did not survive overlapping open")
	}
	info, err := os.Stat(filepath.Join(dir, journalStateFile))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("journal state permissions = %o", info.Mode().Perm())
	}
	page := requireJournalPage(t, active, ReplayQuery{PoolID: "a", Limit: 1})
	if len(page.Data) != 1 || page.Data[0].RequestID != "first" || page.Position != 1 || page.Through != 2 || page.Done {
		t.Fatalf("unexpected first page %+v", page)
	}
	first := page.Data[0]
	if first.ID == "" || first.SchemaVersion != 1 || first.SourceID != identity.SourceID || first.CommittedAt.IsZero() || len(page.Gaps) != 0 {
		t.Fatal("unexpected server-owned event fields or overlapping-writer gap")
	}
	requireJournalAppend(t, old, testJournalEvent("a", "from-draining-worker"))
	bounded := requireJournalPage(t, active, ReplayQuery{PoolID: "a", After: page.Position, Through: &page.Through})
	if len(bounded.Data) != 0 || !bounded.Done || bounded.Position != 2 {
		t.Fatalf("bounded replay included late commit or lost filtered position %+v", bounded)
	}
	tail := requireJournalPage(t, active, ReplayQuery{PoolID: "a", Resume: true, After: bounded.Position})
	if len(tail.Data) != 1 || tail.Data[0].RequestID != "from-draining-worker" || tail.Position != 3 || !tail.Done {
		t.Fatalf("tail lost draining worker's commit %+v", tail)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := active.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := openTestJournal(t, dir, JournalOptions{})
	page = requireJournalPage(t, restarted, ReplayQuery{PoolID: "a", From: first.CommittedAt})
	if len(page.Data) != 2 || page.Data[0].ID != first.ID || page.Data[1].ID != tail.Data[0].ID || len(page.Gaps) != 0 {
		t.Fatalf("restart changed event IDs or coverage %+v", page)
	}
	page = requireJournalPage(t, restarted, ReplayQuery{PoolID: "a", To: first.CommittedAt})
	if !page.Done || len(page.Data) != 0 {
		t.Fatalf("exclusive To included an event at the boundary %+v", page)
	}
}

func TestJournalCrashProcess(t *testing.T) {
	dir := os.Getenv("SUBROUTER_JOURNAL_TEST_CRASH_DIR")
	if dir == "" {
		return
	}
	journal, err := OpenJournal(dir, JournalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	requireJournalAppend(t, journal, testJournalEvent("a", "durable-before-crash"))
	fmt.Fprintln(os.Stdout, "ready")
	if _, err := bufio.NewReader(os.Stdin).ReadByte(); err != nil {
		t.Fatal(err)
	}
	lock, err := lockJournal(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	file, err := os.OpenFile(filepath.Join(dir, "segment-1.data"), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("unpublished tail"); err != nil {
		t.Fatal(err)
	}
	if err := file.Sync(); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

func TestJournalRecoversUnpublishedTail(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestJournalCrashProcess$")
	cmd.Env = append(os.Environ(), "SUBROUTER_JOURNAL_TEST_CRASH_DIR="+dir)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("child did not initialize: %q, %v", line, err)
	}
	active := openTestJournal(t, dir, JournalOptions{})
	first := requireJournalPage(t, active, ReplayQuery{PoolID: "a"})
	if len(first.Data) != 1 || len(first.Gaps) != 0 {
		t.Fatalf("running writer introduced a gap %+v", first)
	}
	if _, err := input.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	recovered := openTestJournal(t, dir, JournalOptions{})
	page := requireJournalPage(t, recovered, ReplayQuery{PoolID: "a"})
	if len(page.Data) != 1 || page.Data[0].ID != first.Data[0].ID || len(page.Gaps) != 1 || page.Gaps[0].Reason != "unclean_shutdown" || page.Gaps[0].Dropped != nil {
		t.Fatalf("recovery changed the committed prefix or hid an uncertain gap %+v", page)
	}
	requireJournalAppend(t, recovered, testJournalEvent("a", "after-restart"))
	tail := requireJournalPage(t, active, ReplayQuery{PoolID: "a", After: first.Position, Resume: true})
	if len(tail.Data) != 1 || tail.Data[0].RequestID != "after-restart" || tail.Position != first.Position+1 {
		t.Fatalf("unpublished data changed resume position %+v", tail)
	}
}

func TestJournalQueueAndCommitFailures(t *testing.T) {
	dir := t.TempDir()
	journal := openTestJournal(t, dir, JournalOptions{QueueSize: 3, PoolQueueSize: 1, BatchSize: 3, FlushInterval: time.Hour})
	if !journal.Enqueue(testJournalEvent("a", "first")) || journal.Enqueue(testJournalEvent("a", "dropped")) ||
		!journal.Enqueue(testJournalEvent("b", "independent-pool")) {
		t.Fatal("one pool consumed its neighbor's queue capacity")
	}
	blockedManifest := filepath.Join(dir, journalStateFile+".pending")
	if err := os.Mkdir(blockedManifest, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := journal.flush(false); err == nil {
		t.Fatal("obstructed atomic publication unexpectedly succeeded")
	}
	before := requireJournalPage(t, journal, ReplayQuery{PoolID: "b"})
	if len(before.Data) != 0 || before.Position != 0 || len(before.Gaps) != 1 || before.Gaps[0].Reason != "commit_failed" {
		t.Fatalf("failed publication advanced position or exposed neighbor's gap %+v", before)
	}
	if err := os.Remove(blockedManifest); err != nil {
		t.Fatal(err)
	}
	if !journal.Enqueue(testJournalEvent("b", "retried")) {
		t.Fatal("writer did not accept work after commit failure")
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := openTestJournal(t, dir, JournalOptions{})
	page := requireJournalPage(t, restarted, ReplayQuery{PoolID: "b"})
	if len(page.Data) != 1 || page.Data[0].RequestID != "retried" || len(page.Gaps) != 1 || page.Gaps[0].Reason != "commit_failed" ||
		page.Gaps[0].Dropped == nil || *page.Gaps[0].Dropped != 1 {
		t.Fatalf("commit recovery lost records or crossed pool scope %+v", page)
	}
	queued, dropped, _ := journal.Stats()
	if queued != 0 || dropped != 3 {
		t.Fatalf("unexpected queue statistics (%d, %d)", queued, dropped)
	}
}

func TestJournalRetentionExpiresCursor(t *testing.T) {
	const segmentBytes = maxJournalEventBytes + journalIndexEntrySize
	options := JournalOptions{MaxBytes: journalReserve + 2*segmentBytes, SegmentBytes: segmentBytes}
	dir := t.TempDir()
	j := openTestJournal(t, dir, options)
	for i := range 4 {
		event := testJournalEvent("a", fmt.Sprint(i))
		event.Model = strings.Repeat("m", 22<<10)
		requireJournalAppend(t, j, event)
	}
	expired := requireJournalPage(t, j, ReplayQuery{PoolID: "a", Resume: true, After: 0})
	if !expired.Expired || expired.Earliest != 3 || len(expired.Gaps) != 1 || expired.Gaps[0].Reason != "retention" {
		t.Fatalf("resume failed to identify retired prefix %+v", expired)
	}
	bootstrap := requireJournalPage(t, j, ReplayQuery{PoolID: "a"})
	if bootstrap.Expired || len(bootstrap.Data) != 2 || bootstrap.Earliest != 3 || bootstrap.Position != 4 || len(bootstrap.Gaps) != 1 {
		t.Fatal("unexpected retained bootstrap")
	}
	page := requireJournalPage(t, j, ReplayQuery{PoolID: "a", From: bootstrap.EarliestAvailableAt})
	if page.Expired || len(page.Data) != 2 || len(page.Gaps) != 0 {
		t.Fatal("valid lower bound returned stale state")
	}
	if _, err := os.Stat(filepath.Join(dir, "segment-1.data")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired segment still exists: %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	options.Retention = time.Nanosecond
	aged := openTestJournal(t, dir, options)
	page = requireJournalPage(t, aged, ReplayQuery{PoolID: "a", Resume: true, After: 3})
	if !page.Expired || page.Earliest != 5 || len(page.Data) != 0 {
		t.Fatalf("time retention incorrectly preserved expired records %+v", page)
	}
}

func TestJournalRotateEpoch(t *testing.T) {
	dir := t.TempDir()
	journal := openTestJournal(t, dir, JournalOptions{})
	requireJournalAppend(t, journal, testJournalEvent("default", "before-restore"))
	if err := RotateJournalEpoch(dir); err == nil {
		t.Fatal("epoch rotated while writer was live")
	}
	original := journal.Identity()
	before := requireJournalPage(t, journal, ReplayQuery{PoolID: "default"})
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	if err := RotateJournalEpoch(dir); err != nil {
		t.Fatal(err)
	}
	journal = openTestJournal(t, dir, JournalOptions{})
	rotated := journal.Identity()
	if rotated.SourceID != original.SourceID || rotated.Epoch == original.Epoch || !bytes.Equal(rotated.CursorKey, original.CursorKey) {
		t.Fatal("rotation changed source or signing key, or reused the old epoch")
	}
	after := requireJournalPage(t, journal, ReplayQuery{PoolID: "default"})
	if journal.StartPosition() != before.Through || len(after.Data) != 1 || after.Data[0].ID != before.Data[0].ID {
		t.Fatal("epoch rotation changed replayed record or start position")
	}
}
