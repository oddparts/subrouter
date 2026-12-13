package proxy

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/fsutil"
)

const (
	v2CalibrationAccountsEnv = "SUBROUTER_V2_CALIBRATION_EXCLUSIVE_ACCOUNTS"
	v2CalibrationFile        = ".v2-calibration.json"
	v2CalibrationVersion     = 2
	v2CalibrationMaxSeries   = 128
	v2CalibrationMaxSamples  = 48
	v2CalibrationMaxCalls    = 64
	v2CalibrationMaxGap      = 5 * time.Minute
	v2CalibrationMaxAge      = 7 * 24 * time.Hour
	v2CalibrationQuantum     = 1.0
)

type v2CalibrationDebit struct {
	WindowID     string
	Unit         string
	Amount       float64
	Source       string
	Samples      int
	Confidence   string
	RateRevision string
}

type v2CalibrationStore struct {
	dir       string
	exclusive map[string]struct{}
	ids       *v2Identities

	mu        sync.Mutex
	persistMu sync.Mutex
	accounts  map[string]*v2CalibrationAccount
	series    map[v2CalibrationKey]*v2CalibrationSeries
}

type v2CalibrationKey struct {
	Provider accounts.Provider `json:"provider"`
	Plan     string            `json:"plan"`
	Window   string            `json:"window"`
	Model    string            `json:"model"`
	Seconds  int64             `json:"seconds"`
}

type v2CalibrationSample struct {
	At      time.Time  `json:"at"`
	Tokens  [4]float64 `json:"tokens"`
	Largest [4]float64 `json:"largest"`
	Calls   int        `json:"calls"`
	Debit   float64    `json:"debit"`
}

type v2CalibrationSeries struct {
	Key     v2CalibrationKey      `json:"key"`
	Samples []v2CalibrationSample `json:"samples"`
	fit     v2CalibrationFit
}

type v2CalibrationFileData struct {
	Version int                   `json:"version"`
	Series  []v2CalibrationSeries `json:"series"`
}

type v2CalibrationAccount struct {
	credential string
	plan       string
	at         time.Time
	windows    map[string]v2CalibrationPoint
	inFlight   int
	batch      v2CalibrationBatch
}

type v2CalibrationPoint struct {
	reset   time.Time
	seconds int64
	used    float64
}

type v2CalibrationObservation struct {
	credential        string
	started, observed time.Time
}

type v2CalibrationBatch struct {
	last      time.Time
	model     string
	sample    v2CalibrationSample
	ambiguous bool
}

type v2CalibrationAttempt struct {
	store   *v2CalibrationStore
	account *v2CalibrationAccount
	started time.Time
	once    sync.Once
}

func newV2CalibrationStore(dir string) *v2CalibrationStore {
	s := &v2CalibrationStore{dir: dir, exclusive: make(map[string]struct{}), accounts: make(map[string]*v2CalibrationAccount), series: make(map[v2CalibrationKey]*v2CalibrationSeries)}
	for field := range strings.SplitSeq(os.Getenv(v2CalibrationAccountsEnv), ",") {
		id := strings.TrimSpace(field)
		if v2IdentityIDValid(id) {
			s.exclusive[id] = struct{}{}
		}
		if len(s.exclusive) == v2CalibrationMaxSeries {
			break
		}
	}
	if s.dir != "" && len(s.exclusive) != 0 {
		s.restore()
	}
	return s
}

func (s *v2CalibrationStore) setIdentities(ids *v2Identities) {
	s.ids = ids
}

func (s *v2CalibrationStore) optedIn(a accounts.Account) (string, bool) {
	// Only the fixed monthly Token Plan window has the needed spend and reset coverage.
	if s == nil || len(s.exclusive) == 0 || s.ids == nil {
		return "", false
	}
	a.Provider = accountProviderFor(a.Provider)
	if a.Provider != accounts.ProviderQwenToken {
		return "", false
	}
	id, err := s.ids.id(a)
	_, ok := s.exclusive[id]
	return id, err == nil && ok
}

// Call with mu held. The credential fence discards in-progress intervals on rotation.
func (s *v2CalibrationStore) account(id string, a accounts.Account) *v2CalibrationAccount {
	fence := usageStatusCredentialKey(a)
	state := s.accounts[id]
	if state == nil || state.credential != fence {
		state = &v2CalibrationAccount{credential: fence}
		s.accounts[id] = state
	}
	return state
}

func (s *v2CalibrationStore) begin(a accounts.Account, at time.Time) *v2CalibrationAttempt {
	id, ok := s.optedIn(a)
	if !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.account(id, a)
	state.inFlight++
	state.batch.ambiguous = state.batch.ambiguous || state.inFlight > 1 || !at.After(state.at)
	return &v2CalibrationAttempt{store: s, account: state, started: at}
}

func (a *v2CalibrationAttempt) finish(model string, usage tokenUsage, complete bool, at time.Time) {
	if a == nil {
		return
	}
	a.once.Do(func() {
		s := a.store
		s.mu.Lock()
		defer s.mu.Unlock()
		state := a.account
		state.inFlight--
		batch := &state.batch
		batch.last = at
		tokens, valid := v2CalibrationTokens(usage)
		if !complete || !valid || !v2CalibrationLabel(model) || !a.started.After(state.at) || !at.After(a.started) ||
			batch.sample.Calls >= v2CalibrationMaxCalls || (batch.model != "" && batch.model != model) {
			batch.ambiguous = true
		}
		if batch.ambiguous {
			return
		}
		batch.model = model
		batch.sample.Calls++
		for i, value := range tokens {
			batch.sample.Tokens[i] += value
			batch.sample.Largest[i] = max(value, batch.sample.Largest[i])
		}
	})
}

func v2CalibrationTokens(usage tokenUsage) ([4]float64, bool) {
	i, r, w, o := usage.InputTokens, usage.CachedInputTokens, usage.CacheWriteInputTokens, usage.OutputTokens
	if i < 0 || r < 0 || w < 0 || o < 0 || i > 1e9 || o > 1e9 || r > i || w > i-r || (i == 0 && o == 0) {
		return [4]float64{}, false
	}
	return [4]float64{float64(i - r - w), float64(r), float64(w), float64(o)}, true
}

func v2CalibrationLabel(label string) bool {
	if len(label) == 0 || len(label) > 128 {
		return false
	}
	for _, ch := range label {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("-_./:+", ch)) {
			return false
		}
	}
	return true
}

func v2CalibrationWindows(row AccountUsageStatus, observed time.Time) map[string]v2CalibrationPoint {
	windows := make(map[string]v2CalibrationPoint)
	for _, w := range row.Windows {
		if w.Name != "monthly" || w.Feature != "" || w.ExtraUsage != nil || w.Used != nil || w.Remaining != nil || w.Limit != nil ||
			!w.ResetAt.After(observed) || math.IsNaN(w.UsedPercent) || w.UsedPercent < 0 || w.UsedPercent >= 100 {
			continue
		}
		if _, duplicate := windows[w.Name]; duplicate {
			return nil
		}
		windows[w.Name] = v2CalibrationPoint{w.ResetAt, w.LimitWindowSeconds, w.UsedPercent}
	}
	return windows
}

func (s *v2CalibrationStore) observe(a accounts.Account, row AccountUsageStatus, now time.Time) {
	id, ok := s.optedIn(a)
	if !ok {
		return
	}
	a = schedulerAccount(a)
	evidence := row.calibrationObservation
	if a.ID != row.ID || a.Provider != row.Provider || !row.UsageFresh || row.UsageThrottled ||
		evidence == nil || evidence.credential != usageStatusCredentialKey(a) {
		return
	}
	t := evidence.observed
	if t.IsZero() || t.After(now) || now.Sub(t) >= usageWindowsTTL || evidence.started.IsZero() || !evidence.started.Before(t) {
		return
	}
	plan := strings.ToLower(strings.TrimSpace(row.PlanType))
	windows := v2CalibrationWindows(row, t)
	if !row.QuotaUsageKnown || !v2CalibrationLabel(plan) || plan == "unknown" {
		windows = nil
	}
	// A physical request that overlaps either quota fetch cannot be assigned to the delta.
	if s.observeInterval(id, a, plan, t, evidence.started, windows) {
		s.persist()
	}
}

func (s *v2CalibrationStore) observeInterval(id string, a accounts.Account, plan string, at, readStart time.Time, windows map[string]v2CalibrationPoint) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.account(id, a)
	if !at.After(state.at) {
		return false
	}
	batch := state.batch
	usable := state.plan == plan && at.Sub(state.at) <= v2CalibrationMaxGap && readStart.After(state.at) &&
		state.inFlight == 0 && !batch.ambiguous && (batch.last.IsZero() || batch.last.Before(readStart))
	previous := state.windows
	state.at, state.plan, state.windows = at, plan, windows
	state.batch = v2CalibrationBatch{ambiguous: state.inFlight != 0 || batch.last.After(at)}
	if !usable {
		return false
	}
	changed := false
	for name, point := range windows {
		prev, exists := previous[name]
		if !exists || !prev.reset.Equal(point.reset) || prev.seconds != point.seconds {
			continue
		}
		delta := point.used - prev.used
		key := v2CalibrationKey{Provider: a.Provider, Plan: plan, Window: name, Seconds: point.seconds}
		if delta < 0 || (batch.sample.Calls == 0 && delta > v2CalibrationQuantum) {
			for candidate := range s.series {
				if candidate.Provider == key.Provider && candidate.Plan == key.Plan && candidate.Window == key.Window && candidate.Seconds == key.Seconds {
					delete(s.series, candidate)
					changed = true
				}
			}
			continue
		}
		if batch.sample.Calls != 0 {
			key.Model = batch.model
			sample := batch.sample
			sample.At, sample.Debit = at, delta
			s.addSample(key, sample)
			changed = true
		}
	}
	return changed
}

func (s *v2CalibrationStore) addSample(key v2CalibrationKey, sample v2CalibrationSample) {
	series := s.series[key]
	if series == nil {
		if len(s.series) >= v2CalibrationMaxSeries {
			var oldest time.Time
			var evict v2CalibrationKey
			for existing, item := range s.series {
				if at := item.Samples[len(item.Samples)-1].At; oldest.IsZero() || at.Before(oldest) {
					oldest, evict = at, existing
				}
			}
			delete(s.series, evict)
		}
		series = &v2CalibrationSeries{Key: key}
		s.series[key] = series
	}
	samples := series.Samples
	if series.fit.revision != "" && math.Abs(v2CalibrationDot(sample.Tokens, series.fit.rates)-sample.Debit) > v2CalibrationQuantum*2 {
		samples = nil
	}
	pos := sort.Search(len(samples), func(i int) bool { return !samples[i].At.Before(sample.At) })
	samples = slices.Insert(samples, pos, sample)
	first := max(0, len(samples)-v2CalibrationMaxSamples)
	for first < len(samples)-1 && samples[first].At.Before(samples[len(samples)-1].At.Add(-v2CalibrationMaxAge)) {
		first++
	}
	series.Samples = slices.Clone(samples[first:])
	series.fit = fitV2Calibration(series.Samples)
}

func (s *v2CalibrationStore) estimate(a accounts.Account, model string, usage tokenUsage, at time.Time) []v2CalibrationDebit {
	id, ok := s.optedIn(a)
	tokens, valid := v2CalibrationTokens(usage)
	if !ok || !valid || !v2CalibrationLabel(model) {
		return nil
	}
	a = schedulerAccount(a)
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.accounts[id]
	if state == nil || state.credential != usageStatusCredentialKey(a) || state.at.After(at) || at.Sub(state.at) >= usageWindowsTTL {
		return nil
	}
	var out []v2CalibrationDebit
	for name, point := range state.windows {
		series := s.series[v2CalibrationKey{Provider: a.Provider, Plan: state.plan, Window: name, Model: model, Seconds: point.seconds}]
		if series == nil || series.fit.revision == "" || !point.reset.After(at) {
			continue
		}
		latest := series.Samples[len(series.Samples)-1].At
		if latest.After(at) || at.Sub(latest) >= v2CalibrationMaxAge {
			continue
		}
		amount, ok := series.fit.estimate(tokens)
		if ok {
			out = append(out, v2CalibrationDebit{name, "percentage_point", amount, "calibration", len(series.Samples), series.fit.confidence, series.fit.revision})
		}
	}
	return out
}

func (s *v2CalibrationStore) persist() {
	if s.dir == "" {
		return
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	data := v2CalibrationFileData{Version: v2CalibrationVersion}
	s.mu.Lock()
	for _, series := range s.series {
		data.Series = append(data.Series, v2CalibrationSeries{Key: series.Key, Samples: slices.Clone(series.Samples)})
	}
	s.mu.Unlock()
	body, err := json.Marshal(data)
	if err == nil {
		_ = fsutil.WriteFileAtomic(filepath.Join(s.dir, v2CalibrationFile), body, 0o600)
	}
}

func (s *v2CalibrationStore) restore() {
	file, err := os.Open(filepath.Join(s.dir, v2CalibrationFile))
	if err != nil {
		return
	}
	defer file.Close()
	const maxBytes = 4 << 20
	body, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || len(body) > maxBytes {
		return
	}
	var data v2CalibrationFileData
	if json.Unmarshal(body, &data) != nil || data.Version != v2CalibrationVersion || len(data.Series) > v2CalibrationMaxSeries {
		return
	}
	for _, series := range data.Series {
		if !v2CalibrationLabel(series.Key.Model) || !v2CalibrationLabel(series.Key.Plan) ||
			series.Key.Provider != accounts.ProviderQwenToken || series.Key.Window != "monthly" ||
			len(series.Samples) == 0 || len(series.Samples) > v2CalibrationMaxSamples {
			continue
		}
		series.fit = fitV2Calibration(series.Samples)
		s.series[series.Key] = &series
	}
}

type v2CalibrationEstimateKey struct{}

func (s Server) bindV2CalibrationEstimate(ctx context.Context, account accounts.Account) {
	slot, _ := ctx.Value(v2CalibrationEstimateKey{}).(*func(string, tokenUsage) []v2CalibrationDebit)
	if slot == nil {
		return
	}
	if _, ok := s.v2Calibration.optedIn(account); ok {
		*slot = func(model string, usage tokenUsage) []v2CalibrationDebit {
			return s.v2Calibration.estimate(account, model, usage, time.Now())
		}
	}
}

func (a *v2CalibrationAttempt) wrap(req *http.Request, response *http.Response, err error) {
	if a == nil {
		return
	}
	if err != nil || response == nil || response.Body == nil || response.StatusCode < 200 || response.StatusCode >= 300 ||
		!tokenUsageCountedRequest(req.Method, req.URL.Path) {
		a.finish("", tokenUsage{}, false, time.Now())
		return
	}
	body := newTokenUsageBody(response.Body, response.Header.Get("Content-Type"), func(result tokenUsageBodyResult) {
		a.finish(result.model, result.usage, result.complete, result.finished)
	})
	body.scanner.acc.trackCompletion = true
	response.Body = body
}
