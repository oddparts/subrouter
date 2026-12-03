package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

const (
	defaultAdmissionLimit = 6
	defaultAdmissionQueue = 64
	// defaultAdmissionSpillQueue is how many requests may wait behind a full
	// account before new ones spill to an account with a free slot. A short
	// queue keeps a session's prompt cache; a long one only adds latency.
	defaultAdmissionSpillQueue = 8
	// Retry-After bounds for a full queue. The queue drains in seconds, so a
	// client told to wait longer idles needlessly, and one told 0 burns its
	// retry attempts against the same full queue.
	minAdmissionRetryAfter = 1
	maxAdmissionRetryAfter = 5
)

var errAdmissionQueueFull = errors.New("upstream admission queue is full")

// errAdmissionPaused rejects a new attempt on an account whose bucket is
// paused for longer than admissionPauseWaitMax. A Claude 429 pauses the
// bucket until the quota reset, which can be hours away: queueing behind that
// held requests until the client gave up and then answered 503 for every
// request once the queue filled (2026-10-14: 1,393 rejections in 19 minutes
// on one account while other accounts had room). Rejecting fast lets the
// caller fail over to another account instead.
var errAdmissionPaused = errors.New("upstream account is paused after a rate limit")

// admissionPauseWaitMax is the longest pause a new attempt still waits out in
// the queue. A bare 429 without a reset pauses for a second; that is cheaper
// to wait than to move a session and lose its prompt cache.
const admissionPauseWaitMax = 5 * time.Second

// A Claude 429 without quota evidence or a Retry-After hint is a short burst
// throttle, not a reason to apply the ten-minute quota fallback.
const claudeTransientThrottleFallback = time.Second

// Reopen a transiently throttled bucket gradually, rather than sending the
// entire queued burst as soon as its cooldown expires: 1, 2, 4, then the
// normal limit, one second apart. Time, rather than a successful response,
// bounds recovery so a cancelled request or a long stream cannot wedge it.
const admissionRecoveryStep = time.Second

// admissionRejected reports a limiter rejection that another account could
// serve: the queue is full or the account is paused.
func admissionRejected(err error) bool {
	return errors.Is(err, errAdmissionQueueFull) || errors.Is(err, errAdmissionPaused) || errors.Is(err, errAccountUnavailable)
}

// subrouterReasonHeader names why subrouter itself answered a request.
const subrouterReasonHeader = "X-Subrouter-Reason"

// admissionReasonQueueFull is the X-Subrouter-Reason for a full admission
// queue, so a client or operator can tell it from an upstream 503.
const admissionReasonQueueFull = "admission_queue_full"

// admissionQueueFullError is errAdmissionQueueFull with the wait the queue
// implies, so the 503 can carry a Retry-After.
type admissionQueueFullError struct {
	retryAfterSeconds int
}

func (e admissionQueueFullError) Error() string { return errAdmissionQueueFull.Error() }

func (e admissionQueueFullError) Is(target error) bool { return target == errAdmissionQueueFull }

// admissionRetryAfterSeconds is the Retry-After for err, or 0 when err is not
// a full admission queue.
func admissionRetryAfterSeconds(err error) int {
	var full admissionQueueFullError
	if errors.As(err, &full) {
		return full.retryAfterSeconds
	}
	if errors.Is(err, errAdmissionQueueFull) {
		return minAdmissionRetryAfter
	}
	return 0
}

// admissionReasonPaused is the X-Subrouter-Reason for an account paused by a
// rate limit when no other account could take the request.
const admissionReasonPaused = "admission_paused"

// writeAdmissionRejected answers a request the admission gate turned away
// after failover found no other account: a full queue, or a long pause.
func writeAdmissionRejected(w http.ResponseWriter, err error) {
	if errors.Is(err, errAccountUnavailable) {
		w.Header().Set(subrouterReasonHeader, "account_unavailable")
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if errors.Is(err, errAdmissionPaused) {
		w.Header().Set("Retry-After", strconv.Itoa(minAdmissionRetryAfter))
		w.Header().Set(subrouterReasonHeader, admissionReasonPaused)
		http.Error(w, errAdmissionPaused.Error(), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Retry-After", strconv.Itoa(admissionRetryAfterSeconds(err)))
	w.Header().Set(subrouterReasonHeader, admissionReasonQueueFull)
	http.Error(w, errAdmissionQueueFull.Error(), http.StatusServiceUnavailable)
}

type admissionKey struct {
	provider accounts.Provider
	account  string
	model    string
}

type admissionWaiter struct {
	ready      chan struct{}
	enqueuedAt time.Time
	// rejected is set under the control mutex before ready is closed when a
	// long pause turns the waiter away instead of granting it a slot.
	rejected bool
	who      admissionSessionKey
	shared   *sharedAdmissionSlot
	ticket   *sharedAdmissionWaiter
}

// admissionSessionKey names the client session a physical attempt belongs
// to. A session fanning out (subagents, workflows) shares one id, so its
// attempts are the ones that pile onto one sticky account.
type admissionSessionKey struct {
	agent   string
	session string
}

// admissionSession is one session's share of the admission gates.
type admissionSession struct {
	weeklyDrainPending bool
	active             int
	queued             int
	peak               int
	served             uint64
	blocked            uint64
	spilled            uint64
	account            string
	lastSeen           time.Time
	// overflowFrom and overflowStreak count consecutive queue-full overflows
	// off one sticky account; an admitted attempt there resets them.
	overflowFrom   string
	overflowStreak int
}

// admissionOverflowMoveAfter is how many queue-full overflows in a row move a
// session off its sticky account. One overflow keeps the session, and its
// prompt cache, where it is; a sticky account that stays full would instead
// make every turn re-write the cache on a random account.
const admissionOverflowMoveAfter = 3

const (
	// admissionSessionIdle is how long an idle session's counters are kept,
	// so a fan-out that just finished is still visible in the snapshot.
	admissionSessionIdle = 15 * time.Minute
	// admissionSessionMax bounds the per-session table. Past it, idle
	// entries are dropped first.
	admissionSessionMax = 1024
	// admissionSessionTop is how many sessions the snapshot lists.
	admissionSessionTop = 20
)

type admissionBucket struct {
	limit     int
	active    int
	waiters   []*admissionWaiter
	pausedTil time.Time
	pausedAt  time.Time
	// Quota recovery must not erase an independent model limit or request
	// throttle that happened to share this bucket's longest pause.
	accountQuotaUntil time.Time
	modelQuotaUntil   time.Time
	throttleUntil     time.Time
	// changed wakes waiters that queued before a pause was applied, so they
	// arm an expiry timer even if every active stream closes during the pause.
	changed chan struct{}
	// recoverSlowly applies only to non-quota Claude 429s. The ramp starts
	// at pausedTil, so another throttle restarts it without shortening a pause.
	recoverSlowly  bool
	served         uint64
	queued         uint64
	blocked        uint64
	throttled      uint64
	peakDemand     int
	queueWaitCount uint64
	queueWaitMSSum uint64
	queueWaitMSMax uint64
}

// finishWaitLocked counts each queue residence exactly once, whether it ends
// in admission, cancellation or rejection. All callers hold the control mutex.
func (b *admissionBucket) finishWaitLocked(waiter *admissionWaiter, now time.Time) {
	if waiter.enqueuedAt.IsZero() {
		return
	}
	waitMS := uint64(max(int64(0), now.Sub(waiter.enqueuedAt).Milliseconds()))
	b.queueWaitCount++
	b.queueWaitMSSum += waitMS
	b.queueWaitMSMax = max(b.queueWaitMSMax, waitMS)
	waiter.enqueuedAt = time.Time{}
}

// admissionControl is the controller-wide physical-attempt gate.
// Local queues retain their ordering and telemetry. An optional shared store
// enforces the same physical-attempt ceiling across overlapping generations.
// The lease spans response-body lifetime, just like the in-flight count.
type admissionControl struct {
	mu          sync.Mutex
	limit       int
	queueCap    int
	spillQueue  int
	buckets     map[admissionKey]*admissionBucket
	modelLimits map[admissionLimitKey]int
	sessions    map[admissionSessionKey]*admissionSession
	shared      *sharedAdmissionStore
}

type admissionLease struct {
	control *admissionControl
	key     admissionKey
	who     admissionSessionKey
	once    sync.Once
	shared  *sharedAdmissionSlot
}

type admissionKeySnapshot struct {
	Provider       accounts.Provider `json:"provider"`
	AccountHash    string            `json:"account_hash"`
	Model          string            `json:"model"`
	Limit          int               `json:"limit"`
	EffectiveLimit int               `json:"effective_limit"`
	Active         int               `json:"active"`
	SharedActive   *int              `json:"shared_active,omitempty"`
	Queued         int               `json:"queued"`
	// PeakDemand is the largest simultaneous active + queued + incoming
	// attempt count, including arrivals rejected by a full or paused gate.
	// It measures demand at this gate, not unconstrained client parallelism.
	PeakDemand     int    `json:"peak_demand"`
	QueuedTotal    uint64 `json:"queued_total"`
	QueueWaitCount uint64 `json:"queue_wait_count"`
	QueueWaitMSSum uint64 `json:"queue_wait_ms_sum"`
	QueueWaitMSMax uint64 `json:"queue_wait_ms_max"`
	Served         uint64 `json:"served"`
	Blocked        uint64 `json:"blocked"`
	Throttled      uint64 `json:"throttled"`
	PausedUntil    string `json:"paused_until,omitempty"`
}

// admissionLimitLocked returns the concurrency allowed now and the next time
// that limit increases. Every admission path uses this under a.mu, including
// spill reservations; waiters also wake on each boundary without an upstream
// response having to complete first.
func (a *admissionControl) admissionLimitLocked(bucket *admissionBucket, now time.Time) (int, time.Time) {
	configured := a.configuredLimitLocked(bucket)
	if bucket.pausedTil.After(now) {
		return 0, bucket.pausedTil
	}
	if !bucket.recoverSlowly {
		return configured, time.Time{}
	}
	limit := min(1, configured)
	elapsed := now.Sub(bucket.pausedTil)
	for elapsed >= admissionRecoveryStep && limit < configured {
		limit = min(configured, limit*2)
		elapsed -= admissionRecoveryStep
	}
	if limit >= configured {
		return configured, time.Time{}
	}
	return limit, now.Add(admissionRecoveryStep - elapsed)
}

// admissionSessionSnapshot is one session's fan-out: how many physical
// attempts it holds and queues across every account right now, its peak, and
// the account it last used. The traffic endpoint is unauthenticated, so it
// carries only a session id prefix: enough to find the session (and the
// client address) in the server log, not enough to send requests as it.
type admissionSessionSnapshot struct {
	Agent         string `json:"agent"`
	SessionPrefix string `json:"session_prefix"`
	Active        int    `json:"active"`
	Queued        int    `json:"queued"`
	Peak          int    `json:"peak"`
	Served        uint64 `json:"served"`
	Blocked       uint64 `json:"blocked"`
	Spilled       uint64 `json:"spilled"`
	AccountHash   string `json:"account_hash,omitempty"`
	LastSeen      string `json:"last_seen"`
}

type admissionSnapshot struct {
	Shared   bool                       `json:"shared,omitempty"`
	Limits   []AdmissionLimit           `json:"limits,omitempty"`
	Limit    int                        `json:"limit"`
	Accounts []admissionKeySnapshot     `json:"accounts,omitempty"`
	Sessions []admissionSessionSnapshot `json:"sessions,omitempty"`
}

func newAdmissionControl() *admissionControl {
	a := &admissionControl{
		limit:      defaultAdmissionLimit,
		queueCap:   defaultAdmissionQueue,
		spillQueue: defaultAdmissionSpillQueue,
		buckets:    make(map[admissionKey]*admissionBucket),
	}
	if dir := strings.TrimSpace(os.Getenv(sharedAdmissionEnv)); dir != "" {
		a.shared = &sharedAdmissionStore{dir: dir, layout: strings.TrimSpace(os.Getenv(sharedAdmissionLayoutEnv))}
	}
	return a
}

func (a *admissionControl) bucketLocked(key admissionKey) *admissionBucket {
	bucket := a.buckets[key]
	if bucket == nil {
		bucket = &admissionBucket{limit: a.modelLimits[admissionLimitKey{key.provider, admissionLimitModel(key.provider, key.model)}]}
		a.buckets[key] = bucket
	}
	if bucket.changed == nil {
		bucket.changed = make(chan struct{})
	}
	return bucket
}

// sessionLocked returns who's counters, creating them, or nil for a request
// without a session.
func (a *admissionControl) sessionLocked(who admissionSessionKey, now time.Time) *admissionSession {
	if who.session == "" {
		return nil
	}
	if a.sessions == nil {
		a.sessions = make(map[admissionSessionKey]*admissionSession)
	}
	entry := a.sessions[who]
	if entry == nil {
		if len(a.sessions) >= admissionSessionMax {
			a.pruneSessionsLocked(now)
		}
		entry = &admissionSession{}
		a.sessions[who] = entry
	}
	entry.lastSeen = now
	return entry
}

// pruneSessionsLocked drops sessions idle past admissionSessionIdle, and if
// the table is still full, the longest-idle sessions holding nothing.
func (a *admissionControl) pruneSessionsLocked(now time.Time) {
	var oldest admissionSessionKey
	var oldestSeen time.Time
	for who, entry := range a.sessions {
		if entry.active > 0 || entry.queued > 0 || entry.weeklyDrainPending {
			continue
		}
		if now.Sub(entry.lastSeen) > admissionSessionIdle {
			delete(a.sessions, who)
			continue
		}
		if oldestSeen.IsZero() || entry.lastSeen.Before(oldestSeen) {
			oldest, oldestSeen = who, entry.lastSeen
		}
	}
	if len(a.sessions) >= admissionSessionMax && !oldestSeen.IsZero() {
		delete(a.sessions, oldest)
	}
}

// grantSessionLocked moves one of who's attempts onto account.
func (a *admissionControl) grantSessionLocked(who admissionSessionKey, account string, fromQueue bool, now time.Time) {
	entry := a.sessionLocked(who, now)
	if entry == nil {
		return
	}
	if fromQueue && entry.queued > 0 {
		entry.queued--
	}
	entry.active++
	entry.served++
	entry.account = account
	if account == entry.overflowFrom {
		entry.overflowFrom, entry.overflowStreak = "", 0
	}
	if load := entry.active + entry.queued; load > entry.peak {
		entry.peak = load
	}
}

// noteQueueFullOverflow records one queue-full overflow off from and reports
// whether the session should now move: the streak reached
// admissionOverflowMoveAfter, which also resets it.
func (a *admissionControl) noteQueueFullOverflow(who admissionSessionKey, from string) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	entry := a.sessionLocked(who, time.Now())
	if entry == nil {
		return false
	}
	entry.spilled++
	if entry.overflowFrom != from {
		entry.overflowFrom, entry.overflowStreak = from, 0
	}
	entry.overflowStreak++
	if entry.overflowStreak < admissionOverflowMoveAfter {
		return false
	}
	entry.overflowFrom, entry.overflowStreak = "", 0
	return true
}

func (a *admissionControl) noteSpill(who admissionSessionKey) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if entry := a.sessionLocked(who, time.Now()); entry != nil {
		entry.spilled++
	}
}

func (a *admissionControl) acquire(ctx context.Context, key admissionKey) (*admissionLease, error) {
	return a.acquireFor(ctx, key, admissionSessionKey{})
}

// acquireFor is acquire with the attempt attributed to who.
func (a *admissionControl) acquireFor(ctx context.Context, key admissionKey, who admissionSessionKey) (*admissionLease, error) {
	if a == nil || key.account == "" {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var waiter *admissionWaiter
	var pending *sharedAdmissionWaiter
	defer func() { pending.release() }()
	for {
		if err := ctx.Err(); err != nil {
			if waiter != nil {
				a.cancelOrReleaseWaiter(key, waiter)
			}
			return nil, err
		}
		now := time.Now()
		a.mu.Lock()
		bucket := a.bucketLocked(key)
		if waiter == nil {
			bucket.peakDemand = max(bucket.peakDemand, bucket.active+len(bucket.waiters)+1)
		}
		limit, nextWake := a.admissionLimitLocked(bucket, now)
		first := waiter == nil && len(bucket.waiters) == 0 || waiter != nil && len(bucket.waiters) > 0 && bucket.waiters[0] == waiter
		if first && bucket.active < limit {
			if waiter != nil {
				pending = waiter.ticket
			}
			shared, available, err := a.trySharedLocked(key, bucket, &pending, true)
			if waiter != nil {
				waiter.ticket = pending
			}
			if err != nil {
				a.mu.Unlock()
				if waiter != nil {
					a.cancelOrReleaseWaiter(key, waiter)
				}
				return nil, err
			}
			if available {
				if err := ctx.Err(); err != nil {
					shared.release()
					a.mu.Unlock()
					if waiter != nil {
						a.cancelOrReleaseWaiter(key, waiter)
					}
					return nil, err
				}
				if waiter != nil {
					copy(bucket.waiters, bucket.waiters[1:])
					bucket.waiters = bucket.waiters[:len(bucket.waiters)-1]
					bucket.finishWaitLocked(waiter, now)
				}
				bucket.active++
				bucket.served++
				a.grantSessionLocked(who, key.account, waiter != nil, now)
				a.wakeLocked(key, bucket, now)
				a.mu.Unlock()
				return &admissionLease{control: a, key: key, who: who, shared: shared}, nil
			}
		}
		if waiter == nil {
			if bucket.pausedTil.Sub(now) > admissionPauseWaitMax {
				bucket.blocked++
				a.mu.Unlock()
				return nil, errAdmissionPaused
			}
			if len(bucket.waiters) >= a.queueCap {
				bucket.blocked++
				if entry := a.sessionLocked(who, now); entry != nil {
					entry.blocked++
				}
				retryAfter := a.retryAfterLocked(bucket)
				a.mu.Unlock()
				return nil, admissionQueueFullError{retryAfterSeconds: retryAfter}
			}
			waiter = &admissionWaiter{ready: make(chan struct{}), who: who, enqueuedAt: now, ticket: pending}
			bucket.waiters = append(bucket.waiters, waiter)
			bucket.queued++
			if entry := a.sessionLocked(who, now); entry != nil {
				entry.queued++
				if load := entry.active + entry.queued; load > entry.peak {
					entry.peak = load
				}
			}
		}
		if a.shared != nil && bucket.active < limit && len(bucket.waiters) > 0 && bucket.waiters[0] == waiter {
			poll := now.Add(50 * time.Millisecond)
			if nextWake.IsZero() || poll.Before(nextWake) {
				nextWake = poll
			}
		}
		changed := bucket.changed
		a.mu.Unlock()

		var timer <-chan time.Time
		var stop func()
		if !nextWake.IsZero() {
			t := time.NewTimer(time.Until(nextWake))
			timer = t.C
			stop = func() { t.Stop() }
		}
		select {
		case <-waiter.ready:
			if stop != nil {
				stop()
			}
			if waiter.rejected {
				waiter.ticket.release()
				return nil, errAdmissionPaused
			}
			return &admissionLease{control: a, key: key, who: who, shared: waiter.shared}, nil
		case <-ctx.Done():
			if stop != nil {
				stop()
			}
			a.cancelOrReleaseWaiter(key, waiter)
			return nil, ctx.Err()
		case <-timer:
			// Re-check both the pause and recovery ramp in FIFO order.
		case <-changed:
			if stop != nil {
				stop()
			}
			// The deadline changed after this request queued. Arm the new
			// timer even when no response remains in flight to wake us.
		}
	}
}

// retryAfterLocked estimates how long a full queue takes to drain: one
// second per limit-sized batch ahead, clamped to a range clients honor.
func (a *admissionControl) retryAfterLocked(bucket *admissionBucket) int {
	limit := a.configuredLimitLocked(bucket)
	if limit < 1 {
		limit = 1
	}
	seconds := (len(bucket.waiters) + limit - 1) / limit
	if seconds < minAdmissionRetryAfter {
		seconds = minAdmissionRetryAfter
	}
	if seconds > maxAdmissionRetryAfter {
		seconds = maxAdmissionRetryAfter
	}
	return seconds
}

// shouldSpill reports whether a new request for key would wait behind at
// least spillQueue others, so it is better placed on another account.
func (a *admissionControl) shouldSpill(key admissionKey) bool {
	if a == nil || key.account == "" || a.spillQueue < 1 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	bucket := a.buckets[key]
	return bucket != nil && len(bucket.waiters) >= a.spillQueue
}

// tryAcquire admits a request on key only if it can start now. A spill
// reserves its target this way, under the same lock that counts the slot,
// so concurrent spillers see each other and spread out instead of all
// picking the one account that looked free.
func (a *admissionControl) tryAcquire(key admissionKey, who admissionSessionKey) (*admissionLease, bool) {
	if a == nil || key.account == "" {
		return nil, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	bucket := a.bucketLocked(key)
	limit, _ := a.admissionLimitLocked(bucket, now)
	if len(bucket.waiters) > 0 || bucket.active >= limit {
		return nil, false
	}
	shared, available, err := a.trySharedLocked(key, bucket, nil, false)
	if err != nil || !available {
		return nil, false
	}
	bucket.active++
	bucket.peakDemand = max(bucket.peakDemand, bucket.active+len(bucket.waiters))
	bucket.served++
	a.grantSessionLocked(who, key.account, false, now)
	return &admissionLease{control: a, key: key, who: who, shared: shared}, true
}

// freeLoad reports whether key would admit a request immediately, and how
// many requests it is already serving, for picking the least-loaded account.
func (a *admissionControl) freeLoad(key admissionKey) (free bool, load int) {
	if a == nil || key.account == "" {
		return false, 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	bucket := a.buckets[key]
	if bucket == nil {
		if a.shared == nil {
			return true, 0
		}
		bucket = a.bucketLocked(key)
	}
	limit, _ := a.admissionLimitLocked(bucket, time.Now())
	free = len(bucket.waiters) == 0 && bucket.active < limit
	active := bucket.active
	if a.shared != nil {
		if err := a.shared.prepare(a.limit, a.modelLimits); err != nil {
			return false, a.configuredLimitLocked(bucket) + len(bucket.waiters)
		}
		var head *sharedAdmissionWaiter
		if len(bucket.waiters) > 0 {
			head = bucket.waiters[0].ticket
		}
		sharedFree, sharedLoad, err := a.shared.capacity(key, a.configuredLimitLocked(bucket), head)
		if err != nil {
			return false, a.configuredLimitLocked(bucket) + len(bucket.waiters)
		}
		active = sharedLoad
		free = free && sharedFree
	}
	return free, active + len(bucket.waiters)
}

func (a *admissionControl) cancelWaiter(key admissionKey, waiter *admissionWaiter) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	bucket := a.buckets[key]
	if bucket == nil {
		return false
	}
	for i, candidate := range bucket.waiters {
		if candidate == waiter {
			copy(bucket.waiters[i:], bucket.waiters[i+1:])
			bucket.waiters = bucket.waiters[:len(bucket.waiters)-1]
			bucket.finishWaitLocked(waiter, time.Now())
			if entry := a.sessions[waiter.who]; entry != nil && entry.queued > 0 {
				entry.queued--
			}
			waiter.ticket.release()
			a.wakeLocked(key, bucket, time.Now())
			return true
		}
	}
	return false
}

func (a *admissionControl) cancelOrReleaseWaiter(key admissionKey, waiter *admissionWaiter) {
	if a.cancelWaiter(key, waiter) {
		return
	}
	a.mu.Lock()
	rejected, shared, ticket := waiter.rejected, waiter.shared, waiter.ticket
	a.mu.Unlock()
	ticket.release()
	if !rejected {
		shared.release()
		a.release(key, waiter.who)
	}
}

func (a *admissionControl) trySharedLocked(key admissionKey, bucket *admissionBucket, pending **sharedAdmissionWaiter, enqueue bool) (*sharedAdmissionSlot, bool, error) {
	if err := a.shared.prepare(a.limit, a.modelLimits); err != nil {
		return nil, false, err
	}
	return a.shared.tryAcquire(key, a.configuredLimitLocked(bucket), pending, enqueue)
}

func (a *admissionControl) signalSharedWaitersLocked(bucket *admissionBucket) {
	if a.shared != nil {
		close(bucket.changed)
		bucket.changed = make(chan struct{})
	}
}

func (a *admissionControl) release(key admissionKey, who admissionSessionKey) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if entry := a.sessions[who]; entry != nil && entry.active > 0 {
		entry.active--
		entry.lastSeen = time.Now()
	}
	bucket := a.buckets[key]
	if bucket == nil {
		return
	}
	if bucket.active > 0 {
		bucket.active--
	}
	a.wakeLocked(key, bucket, time.Now())
}

func (a *admissionControl) wakeLocked(key admissionKey, bucket *admissionBucket, now time.Time) {
	defer a.signalSharedWaitersLocked(bucket)
	limit, _ := a.admissionLimitLocked(bucket, now)
	for bucket.active < limit && len(bucket.waiters) > 0 {
		waiter := bucket.waiters[0]
		shared, available, err := a.trySharedLocked(key, bucket, &waiter.ticket, true)
		if err != nil || !available {
			return
		}
		copy(bucket.waiters, bucket.waiters[1:])
		bucket.waiters = bucket.waiters[:len(bucket.waiters)-1]
		bucket.active++
		bucket.served++
		bucket.finishWaitLocked(waiter, now)
		a.grantSessionLocked(waiter.who, key.account, true, now)
		waiter.shared = shared
		close(waiter.ready)
	}
}

func (a *admissionControl) pause(key admissionKey, until time.Time) {
	a.pauseWithRecovery(key, until, false)
}

func (a *admissionControl) pauseWithRecovery(key admissionKey, until time.Time, recoverSlowly bool) {
	a.pauseWithQuotaScope(key, until, recoverSlowly, false)
}

func (a *admissionControl) pauseWithQuotaScope(key admissionKey, until time.Time, recoverSlowly, modelOnly bool) {
	accountUntil, modelUntil := time.Time{}, time.Time{}
	if !recoverSlowly {
		if modelOnly {
			modelUntil = until
		} else {
			accountUntil = until
		}
	}
	a.pauseWithQuotaDeadlines(key, until, recoverSlowly, accountUntil, modelUntil)
}

func (a *admissionControl) pauseWithQuotaDeadlines(key admissionKey, until time.Time, recoverSlowly bool, accountUntil, modelUntil time.Time) {
	if a == nil || until.IsZero() {
		return
	}
	a.mu.Lock()
	bucket := a.bucketLocked(key)
	bucket.throttled++
	bucket.pausedAt = time.Now()
	if key.provider == accounts.ProviderClaude {
		if recoverSlowly && until.After(bucket.throttleUntil) {
			bucket.throttleUntil = until
		}
		if accountUntil.After(bucket.accountQuotaUntil) {
			bucket.accountQuotaUntil = accountUntil
		}
		if modelUntil.After(bucket.modelQuotaUntil) {
			bucket.modelQuotaUntil = modelUntil
		}
	}
	if until.After(bucket.pausedTil) {
		bucket.pausedTil = until
		bucket.recoverSlowly = recoverSlowly
	} else if !recoverSlowly {
		// A shorter transient hint cannot change an authoritative quota
		// pause into transient recovery. A quota response still wins when
		// its deadline is shorter than an existing transient pause.
		bucket.recoverSlowly = false
	}
	// Requests already queued would otherwise sit out the whole pause. Turn
	// them away like new attempts so their callers can fail over.
	if bucket.pausedTil.Sub(time.Now()) > admissionPauseWaitMax {
		for _, waiter := range bucket.waiters {
			waiter.rejected = true
			waiter.ticket.release()
			bucket.finishWaitLocked(waiter, time.Now())
			if entry := a.sessions[waiter.who]; entry != nil {
				if entry.queued > 0 {
					entry.queued--
				}
				entry.blocked++
			}
			close(waiter.ready)
		}
		bucket.blocked += uint64(len(bucket.waiters))
		bucket.waiters = nil
	}
	close(bucket.changed)
	bucket.changed = make(chan struct{})
	a.mu.Unlock()
}

func (a *admissionControl) observe(key admissionKey, status int, header http.Header, now time.Time) {
	if a == nil || status != http.StatusTooManyRequests {
		return
	}
	until := retryAfterExpiry(header, now)
	recoverSlowly := false
	if key.provider == accounts.ProviderClaude {
		if claudeResponseRejectedForPool(header, key.model) {
			until = claudeExhaustionExpiryForPool(header, now, key.model)
		} else {
			recoverSlowly = true
			// A bare/allowed 429 is a short request throttle, not quota
			// exhaustion. Honor Retry-After when present, without inheriting
			// an unrelated healthy quota window's reset or the quota default.
			if until.IsZero() {
				until = now.Add(claudeTransientThrottleFallback)
			}
		}
	}
	if until.IsZero() {
		until = now.Add(time.Second)
	}
	if key.provider == accounts.ProviderClaude && !recoverSlowly && claudeRejectionIsExplicitlyAccountWide(status, header) {
		accountUntil := claudeExhaustionExpiryForPool(header, now, "")
		modelUntil := time.Time{}
		prefix := claudeQuotaWindowPrefixForPool(key.model)
		if prefix != "" && strings.EqualFold(strings.TrimSpace(claudeHeaderGet(header, "Anthropic-Ratelimit-Unified-"+prefix+"-Status")), "rejected") {
			// A single response can reject both scopes. Exclude account-wide
			// windows when recording the model deadline so a shorter model
			// reset cannot inherit the account's longer hold.
			modelHeader := make(http.Header)
			for _, name := range []string{
				"Anthropic-Ratelimit-Unified-" + prefix + "-Status",
				"Anthropic-Ratelimit-Unified-" + prefix + "-Reset",
				"Anthropic-Ratelimit-Unified-Reset", "Retry-After",
			} {
				if value := claudeHeaderGet(header, name); value != "" {
					modelHeader.Set(name, value)
				}
			}
			modelUntil = claudeExhaustionExpiryForPool(modelHeader, now, key.model)
		}
		a.pauseWithQuotaDeadlines(key, until, false, accountUntil, modelUntil)
		return
	}
	a.pauseWithQuotaScope(key, until, recoverSlowly, !claudeRejectionIsExplicitlyAccountWide(status, header))
}

// paused reports whether an account/model is in an admission cooldown. It is
// deliberately separate from SchedulerRef's quota overlays: transient Claude
// throttles must not appear as exhausted in status or score snapshots.
// pausedUntil is when an account's admission pause ends, or zero when it is
// not paused.
// servingHoldsForAccount projects only currently enforced holds. Optional
// quota observations cannot clear these deadlines or invent a serving pause.
func (a *admissionControl) servingHoldsForAccount(provider accounts.Provider, accountID string, now time.Time) []accounts.ServingHold {
	a.mu.Lock()
	defer a.mu.Unlock()
	var holds []accounts.ServingHold
	for key, bucket := range a.buckets {
		if key.provider != provider || key.account != accountID || !bucket.pausedTil.After(now) {
			continue
		}
		scope := "model"
		if bucket.accountQuotaUntil.After(now) {
			scope = "account"
		}
		reason := "request_cooldown"
		if provider == accounts.ProviderClaude && (bucket.accountQuotaUntil.After(now) || bucket.modelQuotaUntil.After(now)) {
			reason = "quota"
		}
		if bucket.throttleUntil.After(now) || bucket.recoverSlowly {
			reason = "request_rate_limit"
		}
		holds = append(holds, accounts.ServingHold{Reason: reason, Scope: scope, Model: key.model, Until: bucket.pausedTil, Source: "admission"})
	}
	return holds
}

func (a *admissionControl) pausedUntil(key admissionKey, now time.Time) time.Time {
	if a == nil || key.account == "" {
		return time.Time{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if bucket := a.buckets[key]; bucket != nil && bucket.pausedTil.After(now) {
		return bucket.pausedTil
	}
	return time.Time{}
}

func (a *admissionControl) accountPausedUntil(provider accounts.Provider, accountID string, now time.Time) time.Time {
	if a == nil {
		return time.Time{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var until time.Time
	for key, bucket := range a.buckets {
		if key.provider == provider && key.account == accountID && bucket.pausedTil.After(now) && bucket.pausedTil.After(until) {
			until = bucket.pausedTil
		}
	}
	return until
}

func (a *admissionControl) paused(key admissionKey, now time.Time) bool {
	if a == nil || key.account == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	bucket := a.buckets[key]
	return bucket != nil && bucket.pausedTil.After(now)
}

func (l *admissionLease) release() {
	if l == nil || l.control == nil {
		return
	}
	l.once.Do(func() {
		l.shared.release()
		l.control.release(l.key, l.who)
	})
}

func (a *admissionControl) snapshot() admissionSnapshot {
	if a == nil {
		return admissionSnapshot{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := admissionSnapshot{Limit: a.limit, Shared: a.shared != nil}
	for key, limit := range a.modelLimits {
		out.Limits = append(out.Limits, AdmissionLimit{Provider: key.provider, Model: key.model, Limit: limit})
	}
	sort.Slice(out.Limits, func(i, j int) bool {
		if out.Limits[i].Provider != out.Limits[j].Provider {
			return out.Limits[i].Provider < out.Limits[j].Provider
		}
		return out.Limits[i].Model < out.Limits[j].Model
	})
	now := time.Now()
	for key, bucket := range a.buckets {
		limit, _ := a.admissionLimitLocked(bucket, now)
		entry := admissionKeySnapshot{
			Provider:       key.provider,
			AccountHash:    admissionAccountHash(key.account),
			Model:          key.model,
			Limit:          a.configuredLimitLocked(bucket),
			EffectiveLimit: limit,
			Active:         bucket.active,
			Queued:         len(bucket.waiters),
			PeakDemand:     bucket.peakDemand,
			QueuedTotal:    bucket.queued,
			QueueWaitCount: bucket.queueWaitCount,
			QueueWaitMSSum: bucket.queueWaitMSSum,
			QueueWaitMSMax: bucket.queueWaitMSMax,
			Served:         bucket.served,
			Blocked:        bucket.blocked,
			Throttled:      bucket.throttled,
		}
		if a.shared != nil {
			if err := a.shared.prepare(a.limit, a.modelLimits); err == nil {
				if active, err := a.shared.activeCount(key, a.configuredLimitLocked(bucket)); err == nil {
					entry.SharedActive = &active
				}
			}
		}
		if bucket.pausedTil.After(now) {
			entry.PausedUntil = bucket.pausedTil.UTC().Format(time.RFC3339)
		}
		out.Accounts = append(out.Accounts, entry)
	}
	a.pruneSessionsLocked(now)
	for who, entry := range a.sessions {
		session := admissionSessionSnapshot{
			Agent:         who.agent,
			SessionPrefix: admissionSessionPrefix(who.session),
			Active:        entry.active,
			Queued:        entry.queued,
			Peak:          entry.peak,
			Served:        entry.served,
			Blocked:       entry.blocked,
			Spilled:       entry.spilled,
			LastSeen:      entry.lastSeen.UTC().Format(time.RFC3339),
		}
		if entry.account != "" {
			session.AccountHash = admissionAccountHash(entry.account)
		}
		out.Sessions = append(out.Sessions, session)
	}
	// Busiest first: what a session holds now, then the most it ever held.
	sort.Slice(out.Sessions, func(i, j int) bool {
		left, right := out.Sessions[i], out.Sessions[j]
		if l, r := left.Active+left.Queued, right.Active+right.Queued; l != r {
			return l > r
		}
		if left.Peak != right.Peak {
			return left.Peak > right.Peak
		}
		return left.SessionPrefix < right.SessionPrefix
	})
	if len(out.Sessions) > admissionSessionTop {
		out.Sessions = out.Sessions[:admissionSessionTop]
	}
	return out
}

// admissionSessionPrefixLen is the length of the session id shown in the
// traffic snapshot.
const admissionSessionPrefixLen = 8

func admissionSessionPrefix(session string) string {
	if len(session) > admissionSessionPrefixLen {
		return session[:admissionSessionPrefixLen]
	}
	return session
}

func admissionAccountHash(account string) string {
	digest := sha256.Sum256([]byte(account))
	return "sha256:" + hex.EncodeToString(digest[:8])
}

func admissionKeyFor(provider accounts.Provider, accountID, model string) admissionKey {
	if provider == accounts.ProviderClaude && claudeHaikuAdmissionModel(model) {
		model = "claude-haiku"
	}
	if model == "" {
		model = "default"
	}
	return admissionKey{provider: provider, account: accountID, model: model}
}
