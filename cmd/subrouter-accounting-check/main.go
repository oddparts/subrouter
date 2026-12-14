// subrouter-accounting-check reconciles exported accounting events offline.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

const (
	defaultMaxBytes  = 64 << 20
	defaultMaxEvents = 1000000
)

type clientLinks struct {
	Synthetic bool         `json:"synthetic"`
	Links     []clientLink `json:"links"`
}

// event is the feed wire contract. Keeping it local makes this reader independent
// of the router's persistence and event production packages.
type event struct {
	Raw                json.RawMessage `json:"-"`
	SchemaVersion      int             `json:"schema_version"`
	ID                 string          `json:"event_id"`
	Type               string          `json:"type"`
	SourceID           string          `json:"source_id"`
	PoolID             string          `json:"pool_id"`
	ObservedAt         time.Time       `json:"observed_at"`
	CommittedAt        time.Time       `json:"committed_at"`
	KeyID              string          `json:"key_id,omitempty"`
	RequestID          string          `json:"request_id,omitempty"`
	ConnectionID       string          `json:"connection_id,omitempty"`
	SessionRef         string          `json:"session_ref,omitempty"`
	SessionSource      string          `json:"session_source,omitempty"`
	ClientRequestRef   string          `json:"client_request_ref,omitempty"`
	TraceID            string          `json:"trace_id,omitempty"`
	ParentSpanID       string          `json:"parent_span_id,omitempty"`
	AccountID          string          `json:"account_id,omitempty"`
	Provider           string          `json:"provider,omitempty"`
	Model              string          `json:"model,omitempty"`
	RequestedModel     string          `json:"requested_model,omitempty"`
	Protocol           string          `json:"protocol,omitempty"`
	AttemptID          string          `json:"attempt_id,omitempty"`
	Attempt            int             `json:"attempt,omitempty"`
	ProviderRequestRef string          `json:"provider_request_ref,omitempty"`
	Outcome            string          `json:"outcome,omitempty"`
	Reason             string          `json:"reason,omitempty"`
	Status             int             `json:"status,omitempty"`
	DurationMS         *int64          `json:"duration_ms,omitempty"`
	TTFBMS             *int64          `json:"ttfb_ms,omitempty"`
	CountRule          string          `json:"count_rule,omitempty"`
	BucketStart        time.Time       `json:"bucket_start,omitzero"`
	MissingUsage       bool            `json:"missing_usage,omitempty"`
	Complete           *bool           `json:"complete,omitempty"`
	Usage              *usage          `json:"usage,omitempty"`
	Cost               *cost           `json:"cost,omitempty"`
	Quota              *quota          `json:"quota,omitempty"`
	Counts             int             `json:"counted_calls,omitempty"`
}

type usage struct {
	Input        *int64 `json:"input_tokens"`
	Cached       *int64 `json:"cached_input_tokens"`
	CacheWrite   *int64 `json:"cache_write_input_tokens"`
	CacheWrite5m *int64 `json:"cache_write_5m_input_tokens"`
	CacheWrite1h *int64 `json:"cache_write_1h_input_tokens"`
	Output       *int64 `json:"output_tokens"`
	Reasoning    *int64 `json:"reasoning_output_tokens"`
}

type cost struct {
	Kind   string  `json:"kind"`
	Debits []debit `json:"debits"`
}

type debit struct {
	WindowID     string `json:"window_id,omitempty"`
	Unit         string `json:"unit"`
	Amount       string `json:"amount"`
	Source       string `json:"source"`
	RateRevision string `json:"rate_revision,omitempty"`
	Samples      int    `json:"samples,omitempty"`
	Confidence   string `json:"confidence,omitempty"`
}

type quota struct {
	WindowID         string     `json:"window_id"`
	Seconds          int64      `json:"seconds,omitempty"`
	RemainingPercent *float64   `json:"remaining_percent"`
	Remaining        *float64   `json:"remaining"`
	Used             *float64   `json:"used"`
	Limit            *float64   `json:"limit"`
	Unit             string     `json:"unit"`
	ResetAt          *time.Time `json:"reset_at,omitempty"`
	State            string     `json:"state"`
	Source           string     `json:"source"`
	MeasuredAt       *time.Time `json:"measured_at,omitempty"`
}

type clientLink struct {
	SourceID    string `json:"source_id"`
	PoolID      string `json:"pool_id"`
	KeyID       string `json:"key_id"`
	RequestID   string `json:"request_id"`
	SessionRef  string `json:"session_ref,omitempty"`
	RunID       string `json:"run_id,omitempty"`
	ParentRunID string `json:"parent_run_id,omitempty"`
}

type scopeKey struct{ source, pool, key string }
type eventKey struct{ source, pool, id string }
type requestKey struct {
	scopeKey
	request string
}
type unpooledRequestKey struct{ source, key, request string }
type sessionKey struct {
	scopeKey
	ref string
}
type runKey struct {
	scopeKey
	id string
}

type runNode struct {
	Session string
	Parent  string
}

type runTotal struct {
	Own, Tree int64
}

type sessionTotal struct {
	NamedRun    int64 `json:"named_run"`
	SessionOnly int64 `json:"session_only"`
}

type runReport struct {
	SourceID  string `json:"source_id"`
	PoolID    string `json:"pool_id"`
	KeyID     string `json:"key_id"`
	Session   string `json:"session_ref,omitempty"`
	RunID     string `json:"run_id"`
	Parent    string `json:"parent_run_id,omitempty"`
	OwnCalls  int64  `json:"own_calls"`
	TreeCalls int64  `json:"tree_calls"`
}

type sessionReport struct {
	SourceID    string `json:"source_id"`
	PoolID      string `json:"pool_id"`
	KeyID       string `json:"key_id"`
	SessionRef  string `json:"session_ref"`
	NamedRun    int64  `json:"named_run"`
	SessionOnly int64  `json:"session_only"`
}

type report struct {
	CountedCalls        int64             `json:"counted_calls"`
	LinkedSessions      int64             `json:"linked_sessions"`
	NamedRun            int64             `json:"named_run"`
	SessionOnly         int64             `json:"session_only"`
	NoSession           int64             `json:"no_session"`
	AggregateOnly       int64             `json:"aggregate_only"`
	MissingUsage        int64             `json:"missing_usage"`
	DuplicateEvents     int64             `json:"duplicate_events"`
	Gaps                []json.RawMessage `json:"gaps"`
	Complete            *bool             `json:"complete,omitempty"`
	UnknownEvents       map[string]int64  `json:"unknown_events"`
	UnfinishedRequests  int64             `json:"unfinished_requests"`
	UnfinishedAttempts  int64             `json:"unfinished_attempts"`
	ConflictingEventIDs int64             `json:"conflicting_event_ids"`
	ConflictingLinks    int64             `json:"conflicting_links"`
	CrossPoolLinks      int64             `json:"cross_pool_links"`
	Corrections         int64             `json:"corrections"`
	QuotaObservations   int64             `json:"quota_observations"`
	LedgerComparison    *ledgerComparison `json:"ledger_comparison,omitempty"`
	Sessions            []sessionReport   `json:"sessions"`
	Runs                []runReport       `json:"runs"`
}

type ledgerRow struct {
	Hour                 string  `json:"hour"`
	Provider             string  `json:"provider"`
	AccountID            *string `json:"account_id"`
	Model                string  `json:"model"`
	Requests             int64   `json:"requests"`
	RequestsWithoutUsage int64   `json:"requests_without_usage"`
}

type ledgerCoverage struct {
	Source            string   `json:"source"`
	Unit              string   `json:"unit"`
	Resolution        string   `json:"resolution"`
	Available         bool     `json:"available"`
	OmittedDimensions []string `json:"omitted_dimensions"`
	UnreadableRecords int      `json:"unreadable_records"`
}

type ledgerComparison struct {
	Status                string           `json:"status"`
	Scope                 string           `json:"scope"`
	Reason                string           `json:"reason,omitempty"`
	From                  string           `json:"from,omitempty"`
	To                    string           `json:"to,omitempty"`
	BucketsCompared       int              `json:"buckets_compared"`
	RouterRequests        int64            `json:"router_requests"`
	LedgerRequests        int64            `json:"ledger_requests"`
	RouterRequestsMissing int64            `json:"router_requests_without_usage"`
	LedgerRequestsMissing int64            `json:"ledger_requests_without_usage"`
	MismatchCount         int              `json:"mismatch_count"`
	Mismatches            []ledgerMismatch `json:"mismatches"`
}

type ledgerMismatch struct {
	Hour                  string `json:"hour"`
	Provider              string `json:"provider"`
	AccountID             string `json:"account_id"`
	Model                 string `json:"model"`
	RouterRequests        int64  `json:"router_requests"`
	LedgerRequests        int64  `json:"ledger_requests"`
	RouterRequestsMissing int64  `json:"router_requests_without_usage"`
	LedgerRequestsMissing int64  `json:"ledger_requests_without_usage"`
}

type feedPageState struct {
	Pages      int
	HasCursor  bool
	LastCursor *string
	ValidOrder bool
}

type ledgerKey struct{ hour, provider, account, model string }
type ledgerCounts struct{ requests, missing int64 }

type decodedLedger struct {
	Rows          []ledgerRow
	From          string
	To            string
	Partial       bool
	MetadataOK    bool
	Coverage      []ledgerCoverage
	CoveragePages int
	Pages         int
	HasCursor     bool
	LastCursor    *string
	ValidOrder    bool
}

func main() {
	eventsPath := flag.String("events", "-", "accounting event NDJSON or page JSON; - reads stdin")
	linksPath := flag.String("synthetic-links", "", "optional explicitly synthetic client link JSON")
	ledgerPath := flag.String("ledger", "", "optional operator /usage/tokens JSON page or page NDJSON file")
	maxBytes := flag.Int64("max-bytes", defaultMaxBytes, "maximum bytes read across input files")
	maxEvents := flag.Int("max-events", defaultMaxEvents, "maximum accounting events")
	flag.Parse()
	if flag.NArg() != 0 || *maxBytes <= 0 || *maxEvents <= 0 {
		fmt.Fprintln(os.Stderr, "invalid arguments")
		os.Exit(2)
	}
	result, err := run(*eventsPath, *linksPath, *ledgerPath, *maxBytes, *maxEvents)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(result); err != nil {
		fmt.Fprintln(os.Stderr, "write report:", err)
		os.Exit(1)
	}
}

func run(eventsPath, linksPath, ledgerPath string, maxBytes int64, maxEvents int) (report, error) {
	if linksPath == "-" || ledgerPath == "-" {
		return report{}, errors.New("synthetic links and ledger inputs must be files")
	}
	eventReader, closeEvents, err := openInput(eventsPath)
	if err != nil {
		return report{}, fmt.Errorf("open events: %w", err)
	}
	defer closeEvents()
	links := clientLinks{Links: []clientLink{}}
	var linkBytes int64
	var ledgerData []byte
	if linksPath != "" {
		f, closeFile, err := openInput(linksPath)
		if err != nil {
			return report{}, fmt.Errorf("open synthetic links: %w", err)
		}
		data, readErr := readBounded(f, maxBytes)
		closeFile()
		if readErr != nil {
			return report{}, fmt.Errorf("read synthetic links: %w", readErr)
		}
		linkBytes = int64(len(data))
		if err := json.Unmarshal(data, &links); err != nil {
			return report{}, errors.New("decode synthetic links: invalid JSON")
		}
		if err := validateSyntheticLinks(links, maxEvents); err != nil {
			return report{}, err
		}
	}
	remaining := maxBytes - linkBytes
	if ledgerPath != "" {
		f, closeFile, err := openInput(ledgerPath)
		if err != nil {
			return report{}, fmt.Errorf("open ledger: %w", err)
		}
		ledgerData, err = readBounded(f, remaining)
		closeFile()
		if err != nil {
			return report{}, fmt.Errorf("read ledger: %w", err)
		}
		remaining -= int64(len(ledgerData))
	}
	if remaining <= 0 {
		return report{}, errors.New("combined input exceeds max-bytes")
	}
	return analyze(eventReader, links, ledgerData, remaining, maxEvents)
}

func validateSyntheticLinks(links clientLinks, maxEvents int) error {
	if !links.Synthetic {
		return errors.New("synthetic links file must set synthetic=true")
	}
	if len(links.Links) > maxEvents {
		return errors.New("synthetic links exceed max-events")
	}
	return nil
}

func openInput(path string) (io.Reader, func(), error) {
	if path == "-" {
		return os.Stdin, func() {}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, func() {}, err
	}
	return f, func() { _ = f.Close() }, nil
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("input exceeds max-bytes")
	}
	return b, nil
}

func analyze(input io.Reader, links clientLinks, ledgerData []byte, maxBytes int64, maxEvents int) (report, error) {
	data, err := readBounded(input, maxBytes)
	if err != nil {
		return report{}, err
	}
	events, gaps, complete, feedPages, err := decodeEvents(data, maxEvents)
	if err != nil {
		return report{}, err
	}
	result, err := reconcile(events, links, gaps, complete)
	if err != nil {
		return report{}, err
	}
	if len(ledgerData) > 0 {
		result.LedgerComparison, err = compareLedger(events, result.Gaps, complete, feedPages, ledgerData, maxEvents)
		if err != nil {
			return report{}, err
		}
		if result.LedgerComparison.Status != "inconclusive" && result.Corrections > 0 {
			result.LedgerComparison.Status = "inconclusive"
			result.LedgerComparison.Reason = "accounting corrections are not applied by this reader"
		}
		if result.LedgerComparison.Status != "inconclusive" && len(result.UnknownEvents) > 0 {
			result.LedgerComparison.Status = "inconclusive"
			result.LedgerComparison.Reason = "feed contains event types this reader does not classify"
		}
	}
	return result, nil
}

func decodeEvents(data []byte, maxEvents int) ([]event, []json.RawMessage, *bool, feedPageState, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	events := make([]event, 0)
	var gaps []json.RawMessage
	var complete *bool
	pages := feedPageState{ValidOrder: true}
	for record := 1; ; record++ {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err == io.EOF {
			break
		} else if err != nil {
			return nil, nil, nil, feedPageState{}, fmt.Errorf("decode event record %d: invalid JSON", record)
		}
		var envelope struct {
			Data       json.RawMessage   `json:"data"`
			Gaps       []json.RawMessage `json:"gaps"`
			Complete   *bool             `json:"complete"`
			NextCursor json.RawMessage   `json:"next_cursor"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return nil, nil, nil, feedPageState{}, fmt.Errorf("decode event record %d: invalid object", record)
		}
		var batch []event
		if len(envelope.Data) > 0 {
			var records []json.RawMessage
			if err := json.Unmarshal(envelope.Data, &records); err != nil {
				return nil, nil, nil, feedPageState{}, fmt.Errorf("decode event record %d: invalid page data", record)
			}
			for _, eventRaw := range records {
				var item event
				if err := json.Unmarshal(eventRaw, &item); err != nil {
					return nil, nil, nil, feedPageState{}, fmt.Errorf("decode event record %d: invalid event", record)
				}
				item.Raw = append(json.RawMessage(nil), eventRaw...)
				batch = append(batch, item)
			}
			gaps = append(gaps, envelope.Gaps...)
			if pages.Pages > 0 && (!pages.HasCursor || pages.LastCursor == nil) {
				pages.ValidOrder = false
			}
			pages.Pages++
			if len(envelope.NextCursor) > 0 {
				pages.HasCursor = true
				if string(envelope.NextCursor) != "null" {
					var cursor string
					if err := json.Unmarshal(envelope.NextCursor, &cursor); err != nil {
						return nil, nil, nil, feedPageState{}, fmt.Errorf("decode event record %d: invalid next_cursor", record)
					}
					pages.LastCursor = &cursor
				} else {
					pages.LastCursor = nil
				}
			} else {
				pages.HasCursor = false
				pages.LastCursor = nil
			}
			if envelope.Complete != nil {
				if complete == nil {
					v := *envelope.Complete
					complete = &v
				} else {
					*complete = *complete && *envelope.Complete
				}
			}
		} else {
			var item event
			if err := json.Unmarshal(raw, &item); err != nil {
				return nil, nil, nil, feedPageState{}, fmt.Errorf("decode event record %d: invalid event", record)
			}
			item.Raw = append(json.RawMessage(nil), raw...)
			batch = []event{item}
		}
		if len(events)+len(batch) > maxEvents {
			return nil, nil, nil, feedPageState{}, errors.New("event input exceeds max-events")
		}
		events = append(events, batch...)
	}
	return events, gaps, complete, pages, nil
}

func reconcile(events []event, client clientLinks, gaps []json.RawMessage, complete *bool) (report, error) {
	if gaps == nil {
		gaps = []json.RawMessage{}
	}
	r := report{Gaps: gaps, Complete: complete, UnknownEvents: map[string]int64{}, Sessions: []sessionReport{}, Runs: []runReport{}}
	linkMap := map[requestKey]clientLink{}
	linkConflict := map[requestKey]bool{}
	linkPools := map[unpooledRequestKey]map[string]bool{}
	for _, link := range client.Links {
		if link.SourceID == "" || link.PoolID == "" || link.KeyID == "" || link.RequestID == "" {
			continue
		}
		key := requestKey{scopeKey{link.SourceID, link.PoolID, link.KeyID}, link.RequestID}
		unpooled := unpooledRequestKey{link.SourceID, link.KeyID, link.RequestID}
		if linkPools[unpooled] == nil {
			linkPools[unpooled] = map[string]bool{}
		}
		linkPools[unpooled][link.PoolID] = true
		if old, ok := linkMap[key]; ok && old != link {
			linkConflict[key] = true
		}
		linkMap[key] = link
	}
	seen := map[eventKey]event{}
	requestStarts, requestFinished := map[string]bool{}, map[string]bool{}
	attemptStarts, attemptFinished := map[string]bool{}, map[string]bool{}
	runNodes := map[runKey]runNode{}
	runTotals := map[runKey]runTotal{}
	sessions := map[sessionKey]sessionTotal{}
	for _, event := range events {
		k := eventKey{event.SourceID, event.PoolID, event.ID}
		if event.ID != "" && event.SourceID != "" && event.PoolID != "" {
			if old, ok := seen[k]; ok {
				if !sameEvent(old, event) {
					r.ConflictingEventIDs++
					continue
				}
				r.DuplicateEvents++
				continue
			}
			seen[k] = event
		} else if event.Type == "call.counted" {
			return report{}, errors.New("call.counted event missing source, pool, or event ID")
		}
		if event.Type != "call.counted" {
			switch event.Type {
			case "request.started":
				if event.RequestID != "" {
					requestStarts[event.SourceID+"\x00"+event.PoolID+"\x00"+event.RequestID] = true
				}
			case "request.finished":
				if event.RequestID != "" {
					requestFinished[event.SourceID+"\x00"+event.PoolID+"\x00"+event.RequestID] = true
				}
			case "attempt.started":
				if event.AttemptID != "" {
					attemptStarts[event.SourceID+"\x00"+event.PoolID+"\x00"+event.AttemptID] = true
				}
			case "attempt.finished":
				if event.AttemptID != "" {
					attemptFinished[event.SourceID+"\x00"+event.PoolID+"\x00"+event.AttemptID] = true
				}
			case "coverage.gap":
				r.Gaps = append(r.Gaps, event.Raw)
			case "accounting.corrected":
				r.Corrections++
			case "quota.observed":
				r.QuotaObservations++
			default:
				r.UnknownEvents[event.Type]++
			}
			continue
		}
		r.CountedCalls++
		if event.MissingUsage {
			r.MissingUsage++
		}
		sessionRef, runID, parentRunID := "", "", ""
		if event.SessionRef != "" && event.SessionSource != "" {
			sessionRef = event.SessionRef
		}
		if event.RequestID != "" && event.KeyID != "" {
			lk := requestKey{scopeKey{event.SourceID, event.PoolID, event.KeyID}, event.RequestID}
			link, ok := linkMap[lk]
			if ok && linkConflict[lk] {
				r.ConflictingLinks++
			} else if ok && link.SourceID == event.SourceID && link.PoolID == event.PoolID && link.KeyID == event.KeyID {
				if link.SessionRef != "" && sessionRef != "" && link.SessionRef != sessionRef {
					r.ConflictingLinks++
				} else {
					if link.SessionRef != "" {
						sessionRef = link.SessionRef
					}
					runID, parentRunID = link.RunID, link.ParentRunID
				}
			} else if !ok {
				for pool := range linkPools[unpooledRequestKey{event.SourceID, event.KeyID, event.RequestID}] {
					if pool != event.PoolID {
						r.CrossPoolLinks++
						break
					}
				}
			}
		}
		if sessionRef == "" {
			r.NoSession++
			continue
		}
		sk := sessionKey{scopeKey{event.SourceID, event.PoolID, event.KeyID}, sessionRef}
		st := sessions[sk]
		if runID == "" {
			r.SessionOnly++
			st.SessionOnly++
		} else {
			r.NamedRun++
			st.NamedRun++
			rk := runKey{scopeKey{event.SourceID, event.PoolID, event.KeyID}, runID}
			node := runNodes[rk]
			if node.Session != "" && (node.Session != sessionRef || node.Parent != parentRunID) {
				r.ConflictingLinks++
				r.NamedRun--
				st.NamedRun--
				r.SessionOnly++
				st.SessionOnly++
			} else {
				runNodes[rk] = runNode{Session: sessionRef, Parent: parentRunID}
				t := runTotals[rk]
				t.Own++
				t.Tree++
				runTotals[rk] = t
			}
		}
		sessions[sk] = st
	}
	for request := range requestStarts {
		if !requestFinished[request] {
			r.UnfinishedRequests++
		}
	}
	for attempt := range attemptStarts {
		if !attemptFinished[attempt] {
			r.UnfinishedAttempts++
		}
	}
	r.LinkedSessions = r.NamedRun + r.SessionOnly
	// Inclusive totals roll each own contribution through its validated parents.
	for key, total := range runTotals {
		parentID := runNodes[key].Parent
		visited := map[string]bool{key.id: true}
		ancestors := []runKey{}
		cyclic := false
		for depth := 0; parentID != ""; depth++ {
			if depth >= 128 {
				r.UnknownEvents["lineage_depth_exceeded"]++
				break
			}
			if visited[parentID] {
				r.UnknownEvents["lineage_cycle"]++
				cyclic = true
				break
			}
			visited[parentID] = true
			parent := runKey{scopeKey{key.source, key.pool, key.key}, parentID}
			if _, exists := runNodes[parent]; !exists {
				r.UnknownEvents["orphan_run_parent"]++
				break
			}
			ancestors = append(ancestors, parent)
			parentID = runNodes[parent].Parent
		}
		if !cyclic {
			for _, parent := range ancestors {
				pt := runTotals[parent]
				pt.Tree += total.Own
				runTotals[parent] = pt
			}
		}
	}
	for key, node := range runNodes {
		total := runTotals[key]
		r.Runs = append(r.Runs, runReport{key.source, key.pool, key.key, node.Session, key.id, node.Parent, total.Own, total.Tree})
	}
	for session, total := range sessions {
		r.Sessions = append(r.Sessions, sessionReport{session.source, session.pool, session.key, session.ref, total.NamedRun, total.SessionOnly})
	}
	sort.Slice(r.Runs, func(i, j int) bool {
		if r.Runs[i].SourceID != r.Runs[j].SourceID {
			return r.Runs[i].SourceID < r.Runs[j].SourceID
		}
		if r.Runs[i].PoolID != r.Runs[j].PoolID {
			return r.Runs[i].PoolID < r.Runs[j].PoolID
		}
		if r.Runs[i].KeyID != r.Runs[j].KeyID {
			return r.Runs[i].KeyID < r.Runs[j].KeyID
		}
		return r.Runs[i].RunID < r.Runs[j].RunID
	})
	sort.Slice(r.Sessions, func(i, j int) bool {
		if r.Sessions[i].SourceID != r.Sessions[j].SourceID {
			return r.Sessions[i].SourceID < r.Sessions[j].SourceID
		}
		if r.Sessions[i].PoolID != r.Sessions[j].PoolID {
			return r.Sessions[i].PoolID < r.Sessions[j].PoolID
		}
		if r.Sessions[i].KeyID != r.Sessions[j].KeyID {
			return r.Sessions[i].KeyID < r.Sessions[j].KeyID
		}
		return r.Sessions[i].SessionRef < r.Sessions[j].SessionRef
	})
	return r, nil
}

func sameEvent(a, b event) bool {
	if len(a.Raw) > 0 && len(b.Raw) > 0 {
		x, err := canonicalJSON(a.Raw)
		if err != nil {
			return false
		}
		y, err := canonicalJSON(b.Raw)
		if err != nil {
			return false
		}
		return bytes.Equal(x, y)
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

func compareLedger(events []event, gaps []json.RawMessage, complete *bool, feedPages feedPageState, data []byte, maxRows int) (*ledgerComparison, error) {
	comparison := &ledgerComparison{Status: "inconclusive", Scope: "closed-hour request and missing-usage counts by provider, model, and account", Mismatches: []ledgerMismatch{}}
	ledger, err := decodeLedger(data, maxRows)
	if err != nil {
		return nil, err
	}
	comparison.From, comparison.To = ledger.From, ledger.To
	reason := ledgerIncompleteReason(ledger)
	if reason == "" && (complete == nil || !*complete || len(gaps) > 0) {
		reason = "accounting feed coverage is incomplete or unavailable"
	}
	if reason == "" && (feedPages.Pages == 0 || !feedPages.HasCursor || feedPages.LastCursor != nil || !feedPages.ValidOrder) {
		reason = "accounting feed pages are truncated or unordered"
	}
	if reason == "" {
		from, _ := time.Parse(time.RFC3339Nano, ledger.From)
		to, _ := time.Parse(time.RFC3339Nano, ledger.To)
		router := map[ledgerKey]ledgerCounts{}
		seen := map[eventKey]event{}
		for _, event := range events {
			if event.Type != "call.counted" {
				continue
			}
			if event.ID == "" || event.SourceID == "" || event.PoolID == "" {
				reason = "counted events lack scoped event identity"
				break
			}
			eventID := eventKey{event.SourceID, event.PoolID, event.ID}
			if previous, ok := seen[eventID]; ok {
				if !sameEvent(previous, event) {
					reason = "accounting feed has conflicting event IDs"
					break
				}
				continue
			}
			seen[eventID] = event
			if event.BucketStart.IsZero() {
				reason = "counted events lack bucket timestamps"
				break
			}
			bucket := event.BucketStart.UTC()
			if bucket.Before(from) || !bucket.Before(to) {
				continue
			}
			if event.CountRule != "token_usage.requests.v1" || !bucket.Equal(bucket.Truncate(time.Hour)) || event.Provider == "" || event.Model == "" || event.AccountID == "" {
				reason = "counted events lack supported rule or comparison dimensions"
				break
			}
			key := ledgerKey{bucket.Format(time.RFC3339), event.Provider, event.AccountID, strings.ToLower(event.Model)}
			counts := router[key]
			counts.requests++
			if event.MissingUsage {
				counts.missing++
			}
			router[key] = counts
		}
		if reason == "" {
			ledgerCountsByKey := map[ledgerKey]ledgerCounts{}
			for _, row := range ledger.Rows {
				hour, _ := time.Parse(time.RFC3339Nano, row.Hour)
				key := ledgerKey{hour.UTC().Format(time.RFC3339), row.Provider, *row.AccountID, row.Model}
				ledgerCountsByKey[key] = ledgerCounts{row.Requests, row.RequestsWithoutUsage}
			}
			keys := map[ledgerKey]bool{}
			for key := range router {
				keys[key] = true
			}
			for key := range ledgerCountsByKey {
				keys[key] = true
			}
			ordered := make([]ledgerKey, 0, len(keys))
			for key := range keys {
				ordered = append(ordered, key)
			}
			sort.Slice(ordered, func(i, j int) bool {
				a, b := ordered[i], ordered[j]
				if a.hour != b.hour {
					return a.hour < b.hour
				}
				if a.provider != b.provider {
					return a.provider < b.provider
				}
				if a.account != b.account {
					return a.account < b.account
				}
				return a.model < b.model
			})
			comparison.BucketsCompared = len(ordered)
			for _, key := range ordered {
				rc, lc := router[key], ledgerCountsByKey[key]
				comparison.RouterRequests += rc.requests
				comparison.RouterRequestsMissing += rc.missing
				comparison.LedgerRequests += lc.requests
				comparison.LedgerRequestsMissing += lc.missing
				if rc != lc {
					comparison.MismatchCount++
					if len(comparison.Mismatches) < 100 {
						comparison.Mismatches = append(comparison.Mismatches, ledgerMismatch{key.hour, key.provider, key.account, key.model, rc.requests, lc.requests, rc.missing, lc.missing})
					}
				}
			}
			if comparison.MismatchCount == 0 {
				comparison.Status = "matched"
			} else {
				comparison.Status = "mismatch"
			}
		}
	}
	if reason != "" {
		comparison.Reason = reason
	}
	return comparison, nil
}

func decodeLedger(data []byte, maxRows int) (decodedLedger, error) {
	result := decodedLedger{Rows: []ledgerRow{}, Coverage: []ledgerCoverage{}, ValidOrder: true, MetadataOK: true}
	dec := json.NewDecoder(bytes.NewReader(data))
	for pageNum := 1; ; pageNum++ {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err == io.EOF {
			break
		} else if err != nil {
			return decodedLedger{}, fmt.Errorf("decode ledger page %d: invalid JSON", pageNum)
		}
		var page struct {
			Data       json.RawMessage  `json:"data"`
			From       string           `json:"from"`
			To         string           `json:"to"`
			Partial    *bool            `json:"partial"`
			Coverage   []ledgerCoverage `json:"coverage"`
			NextCursor json.RawMessage  `json:"next_cursor"`
		}
		if err := json.Unmarshal(raw, &page); err != nil || len(page.Data) == 0 {
			return decodedLedger{}, fmt.Errorf("decode ledger page %d: expected a token report page", pageNum)
		}
		var rows []ledgerRow
		if err := json.Unmarshal(page.Data, &rows); err != nil {
			return decodedLedger{}, fmt.Errorf("decode ledger page %d: invalid data", pageNum)
		}
		if pageNum == 1 {
			result.From, result.To = page.From, page.To
		} else if result.From != page.From || result.To != page.To {
			return decodedLedger{}, errors.New("ledger pages have different time ranges")
		}
		if page.Partial != nil && *page.Partial {
			result.Partial = true
		}
		if page.Partial == nil || page.From == "" || page.To == "" {
			result.MetadataOK = false
		}
		if len(page.Coverage) > 0 {
			result.CoveragePages++
		}
		result.Coverage = append(result.Coverage, page.Coverage...)
		if result.Pages > 0 && (!result.HasCursor || result.LastCursor == nil) {
			result.ValidOrder = false
		}
		result.Pages++
		if len(page.NextCursor) > 0 {
			result.HasCursor = true
			if string(page.NextCursor) != "null" {
				var cursor string
				if err := json.Unmarshal(page.NextCursor, &cursor); err != nil {
					return decodedLedger{}, fmt.Errorf("decode ledger page %d: invalid next_cursor", pageNum)
				}
				result.LastCursor = &cursor
			} else {
				result.LastCursor = nil
			}
		} else {
			result.HasCursor = false
			result.LastCursor = nil
		}
		if len(result.Rows)+len(rows) > maxRows {
			return decodedLedger{}, errors.New("ledger input exceeds max-events")
		}
		result.Rows = append(result.Rows, rows...)
	}
	return result, nil
}

func ledgerIncompleteReason(ledger decodedLedger) string {
	if ledger.Pages == 0 || ledger.From == "" || ledger.To == "" {
		return "ledger range metadata is missing"
	}
	from, errFrom := time.Parse(time.RFC3339Nano, ledger.From)
	to, errTo := time.Parse(time.RFC3339Nano, ledger.To)
	if errFrom != nil || errTo != nil || !from.Before(to) || to.Sub(from) > 30*24*time.Hour || !from.Equal(from.UTC().Truncate(time.Hour)) || !to.Equal(to.UTC().Truncate(time.Hour)) {
		return "ledger range is not a closed UTC-hour range"
	}
	if to.After(time.Now().UTC().Truncate(time.Hour)) {
		return "ledger range includes an open UTC hour"
	}
	if ledger.Partial {
		return "ledger page reports partial coverage"
	}
	if !ledger.MetadataOK || ledger.CoveragePages != ledger.Pages {
		return "ledger page coverage metadata is incomplete"
	}
	if !ledger.HasCursor || ledger.LastCursor != nil || !ledger.ValidOrder {
		return "ledger pages are truncated or unordered"
	}
	if len(ledger.Coverage) == 0 {
		return "ledger coverage metadata is missing"
	}
	for _, coverage := range ledger.Coverage {
		if coverage.Source != "token_ledger" || coverage.Unit != "token" || coverage.Resolution != "hour" || !coverage.Available || coverage.UnreadableRecords != 0 {
			return "ledger coverage is unavailable or has unreadable records"
		}
		for _, dimension := range coverage.OmittedDimensions {
			if dimension == "account_id" || dimension == "model" {
				return "ledger omits account or model dimensions"
			}
		}
	}
	seen := map[ledgerKey]bool{}
	for _, row := range ledger.Rows {
		if row.AccountID == nil || *row.AccountID == "" || row.Provider == "" || row.Model == "" || row.Requests < 0 || row.RequestsWithoutUsage < 0 || row.RequestsWithoutUsage > row.Requests {
			return "ledger rows omit required dimensions or have invalid counts"
		}
		hour, err := time.Parse(time.RFC3339Nano, row.Hour)
		if err != nil || !hour.Equal(hour.UTC().Truncate(time.Hour)) || hour.Before(from) || !hour.Before(to) {
			return "ledger rows are outside the selected UTC-hour range"
		}
		key := ledgerKey{hour.UTC().Format(time.RFC3339), row.Provider, *row.AccountID, strings.ToLower(row.Model)}
		if seen[key] {
			return "ledger contains duplicate aggregate rows"
		}
		seen[key] = true
	}
	return ""
}

func canonicalJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}
