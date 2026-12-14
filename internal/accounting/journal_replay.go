package accounting

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"time"
)

type ReplayQuery struct {
	PoolID          string
	After           uint64
	Resume          bool
	Through         *uint64
	From, To        time.Time
	Limit, MaxBytes int
}

type ReplayPage struct {
	Data                      []Event
	Position, Through         uint64
	Earliest                  uint64
	EarliestAvailableAt, AsOf time.Time
	Gaps                      []ReplayGap
	Done, Expired             bool
}

type ReplayGap struct {
	Reason              string    `json:"reason"`
	From                time.Time `json:"from"`
	To                  time.Time `json:"to"`
	Dropped             *uint64   `json:"dropped"`
	LastDurablePosition uint64    `json:"last_durable_position"`
	PoolID              string    `json:"pool_id,omitempty"`
}

func addReplayGap(gaps []ReplayGap, gap ReplayGap) []ReplayGap {
	for i, existing := range gaps {
		if existing.PoolID == gap.PoolID && existing.Reason == gap.Reason && existing.LastDurablePosition == gap.LastDurablePosition {
			gaps[i] = mergeReplayGap(existing, gap)
			return gaps
		}
	}
	if len(gaps) < maxJournalGaps {
		return append(gaps, gap)
	}
	oldest := mergeReplayGap(gaps[0], gaps[1])
	copy(gaps[1:], gaps[2:])
	gaps[len(gaps)-1] = gap
	oldest.Reason = "coverage_history_compacted"
	oldest.PoolID = ""
	oldest.Dropped = nil
	gaps[0] = oldest
	return gaps
}

func mergeReplayGap(a, b ReplayGap) ReplayGap {
	if b.From.Before(a.From) {
		a.From = b.From
	}
	if b.To.After(a.To) {
		a.To = b.To
	}
	a.LastDurablePosition = min(a.LastDurablePosition, b.LastDurablePosition)
	if a.Dropped == nil || b.Dropped == nil {
		a.Dropped = nil
	} else {
		count := *a.Dropped + *b.Dropped
		a.Dropped = &count
	}
	return a
}

func removeExpiredGaps(gaps []ReplayGap, cutoff time.Time) []ReplayGap {
	kept := gaps[:0]
	for _, gap := range gaps {
		if !gap.To.Before(cutoff) {
			kept = append(kept, gap)
		}
	}
	return kept
}

func (j *Journal) MarkGap(pool string, at time.Time, reason string) {
	if reason == "" || len(reason) > 64 {
		reason = "producer_loss"
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.closed {
		j.dropLocked(pool, at, reason)
	}
}

func (j *Journal) Replay(ctx context.Context, query ReplayQuery) (ReplayPage, error) {
	select {
	case j.readers <- struct{}{}:
		defer func() { <-j.readers }()
	default:
		return ReplayPage{}, ErrReplayBusy
	}
	if query.Limit <= 0 {
		query.Limit = 100
	}
	query.Limit = min(query.Limit, 500)
	if query.MaxBytes <= 0 {
		query.MaxBytes = 1 << 20
	}
	query.MaxBytes = min(query.MaxBytes, 1<<20)
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	lock, err := lockJournal(ctx, j.dir)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return ReplayPage{}, ErrReplayBusy
		}
		return ReplayPage{}, err
	}
	page, records, scanned, err := j.snapshotReplay(ctx, query)
	closeErr := lock.Close()
	if err := errors.Join(err, closeErr); err != nil {
		return ReplayPage{}, err
	}
	if page.Expired {
		return page, nil
	}
	if err := decodeReplayWindow(ctx, query, &page, records, scanned); err != nil {
		return ReplayPage{}, err
	}
	page.Done = page.Position >= page.Through
	return page, nil
}

func (j *Journal) snapshotReplay(ctx context.Context, query ReplayQuery) (ReplayPage, []replayRecord, uint64, error) {
	state, err := j.loadState()
	if err != nil {
		return ReplayPage{}, nil, 0, err
	}
	if state.Identity.SourceID != j.identity.SourceID || state.Identity.Epoch != j.identity.Epoch {
		return ReplayPage{}, nil, 0, errors.New("accounting journal identity changed while open")
	}
	now := time.Now().UTC()
	if now.Before(state.HeadAt) {
		now = state.HeadAt
	}
	j.expireReplayState(&state, now)
	j.oldest.Store(state.Floor + 1)
	page := ReplayPage{
		Position: max(query.After, state.Floor), Through: state.Head, Earliest: state.Floor + 1,
		AsOf: now, Data: []Event{}, Gaps: []ReplayGap{},
	}
	if len(state.Segments) > 0 {
		page.EarliestAvailableAt = state.Segments[0].FirstAt
	}
	if query.Through != nil {
		page.Through = min(page.Through, *query.Through)
	}
	page.Expired = query.Resume && (query.After < state.Floor || query.After > state.Head ||
		(query.Through != nil && *query.Through > state.Head)) ||
		!query.Resume && state.Floor > 0 && !query.From.IsZero() && !query.From.After(state.FloorAt)
	if state.Floor > 0 && (page.Expired || query.After < state.Floor && !query.Resume && query.From.IsZero()) {
		page.Gaps = append(page.Gaps, ReplayGap{Reason: "retention", To: state.FloorAt, LastDurablePosition: state.Floor})
	}
	j.mu.Lock()
	pending := append([]ReplayGap(nil), j.pendingGaps...)
	j.mu.Unlock()
	page.Gaps = append(page.Gaps, replayGaps(query, state, pending, page.Through)...)
	if page.Expired {
		return page, nil, page.Position, nil
	}
	records, scanned, err := j.readReplayWindow(ctx, state.Segments, query, page.Position, page.Through)
	return page, records, scanned, err
}

func (j *Journal) expireReplayState(state *journalState, now time.Time) {
	cutoff := now.Add(-j.opts.Retention)
	for len(state.Segments) > 0 && state.Segments[0].LastAt.Before(cutoff) {
		state.Floor = state.Segments[0].Last
		state.FloorAt = state.Segments[0].LastAt
		state.Segments = state.Segments[1:]
	}
	state.Gaps = removeExpiredGaps(state.Gaps, cutoff)
}

func replayGaps(query ReplayQuery, state journalState, pending []ReplayGap, through uint64) []ReplayGap {
	gaps := state.Gaps
	if state.Head <= through {
		for _, gap := range pending {
			gap.LastDurablePosition = state.Head
			gaps = addReplayGap(gaps, gap)
		}
	}
	var result []ReplayGap
	for _, gap := range gaps {
		if gap.LastDurablePosition > through || (query.PoolID != "" && gap.PoolID != "" && gap.PoolID != query.PoolID) ||
			(!query.From.IsZero() && gap.To.Before(query.From)) || (!query.To.IsZero() && !gap.From.Before(query.To)) {
			continue
		}
		result = append(result, gap)
	}
	return result
}

type replayRecord struct {
	position uint64
	checksum uint32
	data     []byte
}

func (j *Journal) readReplayWindow(ctx context.Context, segments []journalSegment, query ReplayQuery, position, through uint64) ([]replayRecord, uint64, error) {
	maxRecords := max(query.Limit*4, 64)
	records := make([]replayRecord, 0, min(maxRecords, 500))
	remaining := 1 << 20
	for _, segment := range segments {
		if segment.Last <= position || position >= through {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if (!query.From.IsZero() && segment.LastAt.Before(query.From)) ||
			(!query.To.IsZero() && !segment.FirstAt.Before(query.To)) {
			position = min(segment.Last, through)
			continue
		}
		first := position + 1
		last := min(segment.Last, through, first+uint64(maxRecords-len(records))-1)
		window, size, err := j.copyReplaySegment(segment, first, last, remaining)
		if err != nil {
			return nil, 0, err
		}
		if len(window) == 0 {
			break
		}
		position = window[len(window)-1].position
		records = append(records, window...)
		remaining -= size
		if position < min(segment.Last, through) || len(records) >= maxRecords || remaining == 0 {
			break
		}
	}
	return records, position, nil
}

func (j *Journal) copyReplaySegment(segment journalSegment, first, last uint64, budget int) ([]replayRecord, int, error) {
	path := filepath.Join(j.dir, segment.filename())
	index, err := os.Open(path + ".index")
	if err != nil {
		return nil, 0, err
	}
	defer index.Close()
	start := first
	if first > segment.First {
		start--
	}
	entries := make([]byte, int(last-start+1)*journalIndexEntrySize)
	if _, err := index.ReadAt(entries, int64(start-segment.First)*journalIndexEntrySize); err != nil {
		return nil, 0, err
	}
	var offset uint64
	if start < first {
		offset = binary.BigEndian.Uint64(entries[:8])
		entries = entries[journalIndexEntrySize:]
	}
	end := offset
	count := 0
	for i := 0; i < len(entries); i += journalIndexEntrySize {
		next := binary.BigEndian.Uint64(entries[i : i+8])
		if next <= end || next > uint64(segment.Size) || next-end > maxJournalEventBytes {
			return nil, 0, errors.New("invalid accounting journal index")
		}
		if next-offset > uint64(budget) {
			break
		}
		end = next
		count++
	}
	if count == 0 {
		return nil, 0, nil
	}
	data, err := os.Open(path + ".data")
	if err != nil {
		return nil, 0, err
	}
	defer data.Close()
	raw := make([]byte, end-offset)
	if _, err := data.ReadAt(raw, int64(offset)); err != nil {
		return nil, 0, err
	}
	window := make([]replayRecord, 0, count)
	previous := uint64(0)
	for i := range count {
		entry := entries[i*journalIndexEntrySize:]
		end := binary.BigEndian.Uint64(entry[:8]) - offset
		window = append(window, replayRecord{
			position: first + uint64(i), checksum: binary.BigEndian.Uint32(entry[8:]), data: raw[previous:end],
		})
		previous = end
	}
	return window, len(raw), nil
}

func decodeReplayWindow(ctx context.Context, query ReplayQuery, page *ReplayPage, records []replayRecord, scanned uint64) error {
	output := 0
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(page.Data) >= query.Limit {
			page.Position = record.position - 1
			return nil
		}
		if crc32.ChecksumIEEE(record.data) != record.checksum {
			return errors.New("accounting journal record checksum mismatch")
		}
		var event Event
		if err := json.Unmarshal(record.data, &event); err != nil {
			return errors.New("invalid accounting journal record")
		}
		if (query.PoolID != "" && query.PoolID != event.PoolID) ||
			(!query.From.IsZero() && event.CommittedAt.Before(query.From)) ||
			(!query.To.IsZero() && !event.CommittedAt.Before(query.To)) {
			continue
		}
		length := len(record.data) + 1
		if length > query.MaxBytes-output {
			if len(page.Data) == 0 {
				return errors.New("accounting journal record exceeds replay page limit")
			}
			page.Position = record.position - 1
			return nil
		}
		page.Data = append(page.Data, event)
		output += length
	}
	page.Position = scanned
	return nil
}
