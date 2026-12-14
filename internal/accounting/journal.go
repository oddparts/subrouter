package accounting

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxJournalEventBytes = 32 << 10
	maxJournalGaps       = 64
	maxJournalPoolBytes  = 144
	maxJournalSegments   = 256
	journalReserve       = 1 << 20
)

var (
	ErrReplayBusy             = errors.New("accounting replay is busy")
	ErrJournalCommitUncertain = errors.New("accounting journal publication durability is uncertain")
)

var errJournalClosed = errors.New("accounting journal is closed")

type JournalOptions struct {
	MaxBytes      int64
	SegmentBytes  int64
	Retention     time.Duration
	FlushInterval time.Duration
	QueueSize     int
	PoolQueueSize int
	BatchSize     int
}

func (o JournalOptions) defaults() (JournalOptions, error) {
	if o.MaxBytes == 0 {
		o.MaxBytes = 4 << 30
	}
	if o.SegmentBytes == 0 {
		o.SegmentBytes = min(16<<20, o.MaxBytes-journalReserve)
	}
	if o.Retention == 0 {
		o.Retention = 30 * 24 * time.Hour
	}
	if o.FlushInterval == 0 {
		o.FlushInterval = 50 * time.Millisecond
	}
	if o.QueueSize == 0 {
		o.QueueSize = 2048
	}
	if o.PoolQueueSize == 0 {
		o.PoolQueueSize = min(512, o.QueueSize)
	}
	if o.BatchSize == 0 {
		o.BatchSize = min(128, o.QueueSize)
	}
	if o.MaxBytes <= journalReserve || o.SegmentBytes < maxJournalEventBytes+journalIndexEntrySize || o.SegmentBytes > o.MaxBytes-journalReserve ||
		o.Retention < 0 || o.FlushInterval < 0 || o.QueueSize < 1 || o.QueueSize > 16384 ||
		o.PoolQueueSize < 1 || o.PoolQueueSize > o.QueueSize || o.BatchSize < 1 || o.BatchSize > min(512, o.QueueSize) {
		return o, errors.New("invalid accounting journal limits")
	}
	return o, nil
}

type JournalIdentity struct {
	SourceID  string `json:"source_id"`
	Epoch     string `json:"epoch"`
	CursorKey []byte `json:"cursor_key"`
}

type Journal struct {
	dir       string
	opts      JournalOptions
	identity  JournalIdentity
	start     uint64
	writer    *os.File
	wake      chan struct{}
	stop      chan struct{}
	done      chan struct{}
	readers   chan struct{}
	closeOnce sync.Once
	appenders sync.WaitGroup
	closeErr  error
	oldest    atomic.Uint64
	dropped   atomic.Uint64

	mu          sync.Mutex
	closed      bool
	queue       []queuedEvent
	poolQueued  map[string]int
	pendingGaps []ReplayGap
}

type queuedEvent struct {
	data []byte
	pool string
	at   time.Time
}

func OpenJournal(dir string, opts JournalOptions) (*Journal, error) {
	opts, err := opts.defaults()
	if err != nil {
		return nil, err
	}
	j := &Journal{
		dir: dir, opts: opts, wake: make(chan struct{}, 1), stop: make(chan struct{}),
		done: make(chan struct{}), readers: make(chan struct{}, 4),
		poolQueued: make(map[string]int),
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := j.open(); err != nil {
		return nil, err
	}
	go j.run()
	return j, nil
}

func (j *Journal) Identity() JournalIdentity {
	identity := j.identity
	identity.CursorKey = append([]byte(nil), identity.CursorKey...)
	return identity
}

func (j *Journal) StartPosition() uint64 {
	return j.start
}

func (j *Journal) Stats() (queued int, dropped uint64, oldest uint64) {
	j.mu.Lock()
	queued = len(j.queue)
	j.mu.Unlock()
	return queued, j.dropped.Load(), j.oldest.Load()
}

func prepareJournalEvent(event Event) (queuedEvent, error) {
	if event.Type == "" || event.PoolID == "" || len(event.PoolID) > maxJournalPoolBytes {
		return queuedEvent{}, errors.New("invalid accounting event type or pool")
	}
	event.ID = ""
	event.SourceID = ""
	event.SchemaVersion = 1
	event.CommittedAt = time.Time{}
	event.ObservedAt = event.ObservedAt.UTC()
	if event.ObservedAt.IsZero() {
		event.ObservedAt = time.Now().UTC()
	}
	data, err := json.Marshal(event)
	if err != nil || len(data) > maxJournalEventBytes-256 {
		return queuedEvent{}, errors.New("invalid or oversized accounting event")
	}
	return queuedEvent{data: data, pool: event.PoolID, at: event.ObservedAt}, nil
}

// Enqueue accepts a snapshot for asynchronous commit. A true result is not a durability acknowledgement.
func (j *Journal) Enqueue(event Event) bool {
	queued, err := prepareJournalEvent(event)
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return false
	}
	if err != nil {
		j.dropLocked(event.PoolID, event.ObservedAt, "invalid_event")
		return false
	}
	if len(j.queue) >= j.opts.QueueSize || j.poolQueued[queued.pool] >= j.opts.PoolQueueSize {
		j.dropLocked(queued.pool, queued.at, "queue_full")
		return false
	}
	j.queue = append(j.queue, queued)
	j.poolQueued[queued.pool]++
	if len(j.queue) >= j.opts.BatchSize {
		select {
		case j.wake <- struct{}{}:
		default:
		}
	}
	return true
}

func (j *Journal) dropLocked(pool string, at time.Time, reason string) {
	j.dropped.Add(1)
	if at.IsZero() || at.Year() < 0 || at.Year() > 9999 {
		at = time.Now().UTC()
	}
	if len(pool) > maxJournalPoolBytes {
		pool = ""
	}
	one := uint64(1)
	j.pendingGaps = addReplayGap(j.pendingGaps, ReplayGap{
		PoolID: pool, From: at.UTC(), To: at.UTC(), Reason: reason, Dropped: &one,
	})
}

// Append synchronously commits events for callers that need a durability acknowledgement.
func (j *Journal) Append(events ...Event) error {
	if len(events) > 512 {
		return errors.New("accounting append batch too large")
	}
	queued := make([]queuedEvent, 0, len(events))
	for _, event := range events {
		item, err := prepareJournalEvent(event)
		if err != nil {
			return err
		}
		queued = append(queued, item)
	}
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return errJournalClosed
	}
	j.appenders.Add(1)
	j.mu.Unlock()
	defer j.appenders.Done()
	return j.commit(context.Background(), queued, nil, false)
}

func (j *Journal) Close() error {
	j.closeOnce.Do(func() {
		j.mu.Lock()
		j.closed = true
		j.mu.Unlock()
		j.appenders.Wait()
		close(j.stop)
	})
	<-j.done
	return j.closeErr
}

func (j *Journal) run() {
	defer close(j.done)
	flush := time.NewTicker(j.opts.FlushInterval)
	defer flush.Stop()
	maintenance := time.NewTicker(time.Second)
	defer maintenance.Stop()
	for {
		select {
		case <-j.stop:
			for j.hasQueue() {
				if err := j.flush(false); err != nil && j.hasQueue() {
					j.closeErr = err
					break
				}
			}
			j.closeErr = errors.Join(j.closeErr, j.flush(true))
			j.closeErr = errors.Join(j.closeErr, j.closeWriter())
			return
		case <-j.wake:
			_ = j.flush(false)
		case <-flush.C:
			_ = j.flush(false)
		case <-maintenance.C:
			_ = j.flush(true)
		}
	}
}

func (j *Journal) hasQueue() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.queue) != 0
}

func (j *Journal) flush(maintain bool) error {
	j.mu.Lock()
	idle := len(j.queue) == 0 && len(j.pendingGaps) == 0
	j.mu.Unlock()
	if idle && !maintain {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	lock, err := lockJournal(ctx, j.dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	state, err := j.loadState()
	if err != nil {
		return err
	}
	j.mu.Lock()
	count := min(j.opts.BatchSize, len(j.queue))
	batch := append([]queuedEvent(nil), j.queue[:count]...)
	j.queue = append(j.queue[:0], j.queue[count:]...)
	clear(j.queue[len(j.queue) : len(j.queue)+count])
	for _, item := range batch {
		j.poolQueued[item.pool]--
		if j.poolQueued[item.pool] == 0 {
			delete(j.poolQueued, item.pool)
		}
	}
	gaps := j.pendingGaps
	j.pendingGaps = nil
	if len(j.queue) >= j.opts.BatchSize {
		select {
		case j.wake <- struct{}{}:
		default:
		}
	}
	j.mu.Unlock()
	if err := j.update(ctx, &state, batch, gaps, maintain); err != nil {
		j.mu.Lock()
		defer j.mu.Unlock()
		uncertain := errors.Is(err, ErrJournalCommitUncertain)
		for _, gap := range gaps {
			if uncertain {
				gap.Reason = "commit_uncertain"
				gap.Dropped = nil
			}
			j.pendingGaps = addReplayGap(j.pendingGaps, gap)
		}
		for _, item := range batch {
			if uncertain {
				j.pendingGaps = addReplayGap(j.pendingGaps, ReplayGap{
					PoolID: item.pool, Reason: "commit_uncertain", From: item.at, To: item.at,
				})
			} else {
				j.dropLocked(item.pool, item.at, "commit_failed")
			}
		}
		return err
	}
	return nil
}
