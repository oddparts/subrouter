package proxy

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func (s Server) v2Diagnostics(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, v2Base)
	if path == "/diagnostics" {
		path += "/"
	}
	if r.Method != http.MethodGet {
		piError(w, "", http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	if path == "/diagnostics/metrics" && matchesConfiguredBearerToken(r, s.MetricsToken, "") {
		if s.Accounting == nil {
			http.Error(w, "accounting unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		s.Accounting.WritePrometheus(w)
		return
	}
	ids := v2DiagnosticIDs{store: s.v2IDs, accounts: s.accountListContext(r.Context()), byKey: map[string]string{}}
	switch path {
	case "/diagnostics/errors":
		s.v2DiagnosticErrors(w, r, ids)
	case "/diagnostics/account-state":
		s.v2DiagnosticAccountState(w, r, ids)
	case "/diagnostics/credential-failures":
		s.v2DiagnosticCredentialFailures(w, r, ids)
	case "/diagnostics/capacity":
		s.v2DiagnosticCapacity(w, r, ids)
	case "/diagnostics/placements":
		s.v2DiagnosticPlacements(w, r, ids)
	case "/diagnostics/traffic":
		snapshot := s.Traffic.Snapshot(s.StreamDrops, time.Now())
		writeJSON(w, map[string]any{
			"started_at": snapshot.StartedAt, "uptime_seconds": snapshot.UptimeSeconds,
			"version": snapshot.Version, "requests": snapshot.Requests,
			"responses": snapshot.Responses, "proxy_5xx": snapshot.Proxy5xx,
			"upstream_5xx": snapshot.Upstream5xx, "client_aborts": snapshot.ClientAborts,
		})
	case "/diagnostics/streams":
		writeJSON(w, s.StreamDrops.Snapshot())
	case "/diagnostics/metrics":
		s.v2DiagnosticMetrics(w, r, ids)
	case "/diagnostics/transcript-stats":
		s.handleTranscriptStats(w, r)
	default:
		piError(w, "", http.StatusNotFound, "not_found_error", "Unknown endpoint")
	}
}

type v2DiagnosticIDs struct {
	store    *v2Identities
	accounts []accounts.Account
	byKey    map[string]string
}

func (i *v2DiagnosticIDs) id(provider accounts.Provider, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	provider = accounts.Provider(provider)
	key := string(provider) + "\x00" + raw
	if id := i.byKey[key]; id != "" {
		return id, nil
	}
	var account accounts.Account
	for _, candidate := range i.accounts {
		if candidate.ID == raw && accountProviderOrCodex(candidate) == provider {
			account = candidate
			break
		}
	}
	if account.ID == "" {
		account = accounts.Account{ID: raw, Provider: provider}
	}
	id, err := i.store.id(account)
	if err != nil {
		return "", err
	}
	i.byKey[key] = id
	return id, nil
}

type v2DiagnosticError struct {
	ID        uint64                 `json:"id"`
	At        time.Time              `json:"at"`
	Provider  accounts.Provider      `json:"provider"`
	Stage     string                 `json:"stage"`
	Code      string                 `json:"code"`
	Status    int                    `json:"status,omitempty"`
	RequestID string                 `json:"request_id,omitempty"`
	AccountID string                 `json:"account_id,omitempty"`
	Snapshot  *v2AccountPoolSnapshot `json:"snapshot,omitempty"`
}

func (s Server) v2DiagnosticErrors(w http.ResponseWriter, r *http.Request, ids v2DiagnosticIDs) {
	from, to, err := v2Range(r)
	if err != nil {
		piError(w, "", http.StatusBadRequest, "invalid_request_error", "Invalid time range")
		return
	}
	report := s.ErrorEvents.Query(ErrorEventQuery{Limit: errorEventMemoryLimit})
	rows := make([]v2DiagnosticError, 0, len(report.Events))
	for _, event := range report.Events {
		if !v2DiagnosticWithin(event.At, from, to) {
			continue
		}
		accountID, err := ids.id(event.Provider, event.Account)
		if err != nil {
			piError(w, "", http.StatusServiceUnavailable, "api_error", "Diagnostics identity lookup failed")
			return
		}
		var nested *v2AccountPoolSnapshot
		if snapshot, ok := report.Snapshots[strconv.FormatUint(event.SnapshotID, 10)]; ok {
			converted := v2AccountPoolSnapshot{
				At: snapshot.At, Provider: snapshot.Provider, PoolModel: snapshot.PoolModel,
				Total: snapshot.Total, UsableNew: snapshot.UsableNew, Usable: snapshot.Usable,
				Accounts: make([]v2AccountPoolState, 0, len(snapshot.Accounts)),
			}
			for _, state := range snapshot.Accounts {
				id, err := ids.id(snapshot.Provider, state.Account)
				if err != nil {
					piError(w, "", http.StatusServiceUnavailable, "api_error", "Diagnostics identity lookup failed")
					return
				}
				converted.Accounts = append(converted.Accounts, v2AccountPoolState{
					AccountID: id, Tier: state.Tier, Known: state.Known,
					Fresh: state.Fresh, Headroom: state.Headroom, ShortHeadroom: state.ShortHeadroom,
					WeeklyHeadroom: state.WeeklyHeadroom, ModelHeadroom: state.ModelHeadroom,
					UsableNew: state.UsableNew, Exhausted: state.Exhausted, ResetAt: state.ResetAt,
					Blocked: state.Blocked, BlockedUntil: state.BlockedUntil,
					Inflight: state.Inflight, Sessions: state.Sessions, ActiveSessions: state.ActiveSessions,
				})
			}
			nested = &converted
		}
		rows = append(rows, v2DiagnosticError{
			ID: event.ID, At: event.At, Provider: event.Provider,
			Stage: event.ErrorClass, Code: event.ErrorClass, Status: event.Status,
			RequestID: event.RequestID, AccountID: accountID, Snapshot: nested,
		})
	}
	v2Page(w, r, rows)
}

func (s Server) v2DiagnosticAccountState(w http.ResponseWriter, r *http.Request, ids v2DiagnosticIDs) {
	providers := make(map[accounts.Provider]struct{})
	for _, account := range ids.accounts {
		providers[accountProviderOrCodex(account)] = struct{}{}
	}
	ordered := make([]accounts.Provider, 0, len(providers))
	for provider := range providers {
		ordered = append(ordered, provider)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	out := make([]v2AccountPoolSnapshot, 0, len(ordered))
	for _, provider := range ordered {
		snapshot := s.accountPoolSnapshot(r.Context(), provider, "")
		converted := v2AccountPoolSnapshot{
			At: snapshot.At, Provider: snapshot.Provider, PoolModel: snapshot.PoolModel,
			Total: snapshot.Total, UsableNew: snapshot.UsableNew, Usable: snapshot.Usable,
			Accounts: make([]v2AccountPoolState, 0, len(snapshot.Accounts)),
		}
		for _, state := range snapshot.Accounts {
			accountID, err := ids.id(snapshot.Provider, state.Account)
			if err != nil {
				piError(w, "", http.StatusServiceUnavailable, "api_error", "Diagnostics identity lookup failed")
				return
			}
			converted.Accounts = append(converted.Accounts, v2AccountPoolState{
				AccountID: accountID, Tier: state.Tier, Known: state.Known,
				Fresh: state.Fresh, Headroom: state.Headroom, ShortHeadroom: state.ShortHeadroom,
				WeeklyHeadroom: state.WeeklyHeadroom, ModelHeadroom: state.ModelHeadroom,
				UsableNew: state.UsableNew, Exhausted: state.Exhausted, ResetAt: state.ResetAt,
				Blocked: state.Blocked, BlockedUntil: state.BlockedUntil,
				Inflight: state.Inflight, Sessions: state.Sessions, ActiveSessions: state.ActiveSessions,
			})
		}
		out = append(out, converted)
	}
	writeJSON(w, map[string]any{"pools": out})
}

type v2AccountPoolSnapshot struct {
	At        time.Time            `json:"at"`
	Provider  accounts.Provider    `json:"provider"`
	PoolModel string               `json:"pool_model,omitempty"`
	Total     int                  `json:"total"`
	UsableNew int                  `json:"usable_new"`
	Usable    int                  `json:"usable"`
	Accounts  []v2AccountPoolState `json:"accounts"`
}

type v2AccountPoolState struct {
	AccountID      string     `json:"account_id"`
	Tier           string     `json:"tier"`
	Known          bool       `json:"known"`
	Fresh          bool       `json:"fresh,omitempty"`
	Headroom       float64    `json:"headroom"`
	ShortHeadroom  float64    `json:"short_headroom"`
	WeeklyHeadroom float64    `json:"weekly_headroom"`
	ModelHeadroom  *float64   `json:"model_headroom,omitempty"`
	UsableNew      bool       `json:"usable_new"`
	Exhausted      bool       `json:"exhausted"`
	ResetAt        *time.Time `json:"reset_at,omitempty"`
	Blocked        bool       `json:"blocked,omitempty"`
	BlockedUntil   *time.Time `json:"blocked_until,omitempty"`
	Inflight       int        `json:"inflight,omitempty"`
	Sessions       int        `json:"sessions,omitempty"`
	ActiveSessions int        `json:"active_sessions,omitempty"`
}

type v2CredentialFailure struct {
	AccountID string     `json:"account_id"`
	Kind      string     `json:"kind"`
	Status    int        `json:"status,omitempty"`
	RequestID string     `json:"request_id,omitempty"`
	Source    string     `json:"source,omitempty"`
	FirstSeen time.Time  `json:"first_seen"`
	LastOKAt  *time.Time `json:"last_ok_at,omitempty"`
}

type v2CapacityAccount struct {
	ID             string              `json:"id"`
	Last15m        CodexCapacityWindow `json:"last_15m"`
	Last1h         CodexCapacityWindow `json:"last_1h"`
	Last24h        CodexCapacityWindow `json:"last_24h"`
	Streak         int                 `json:"streak"`
	StreakEpisodes int                 `json:"streak_episodes"`
	StreakSince    string              `json:"streak_since,omitempty"`
	Persistent     bool                `json:"persistent"`
	MarkedUntil    string              `json:"marked_until,omitempty"`
	MarkTTL        string              `json:"mark_ttl,omitempty"`
	TaintedUntil   string              `json:"tainted_until,omitempty"`
	TaintCount     uint64              `json:"taint_count,omitempty"`
	LastFailure    string              `json:"last_failure,omitempty"`
	LastSuccess    string              `json:"last_success,omitempty"`
	TotalFailures  uint64              `json:"total_failures"`
	TotalEpisodes  uint64              `json:"total_episodes"`
	TotalSuccesses uint64              `json:"total_successes"`
}

type v2CapacityEvent struct {
	Time               time.Time `json:"time"`
	Transport          string    `json:"transport"`
	Region             string    `json:"region,omitempty"`
	AccountID          string    `json:"account_id,omitempty"`
	Model              string    `json:"model,omitempty"`
	Tier               string    `json:"tier,omitempty"`
	Outcome            string    `json:"outcome"`
	ClientRetryAdvised bool      `json:"client_retry_advised,omitempty"`
	Attempts           int       `json:"attempts,omitempty"`
}

type v2CapacityEvents struct {
	Counts        []CodexCapacityEventCount `json:"counts"`
	ClientVisible []v2CapacityEvent         `json:"recent_client_visible"`
}

func (s Server) v2DiagnosticCredentialFailures(w http.ResponseWriter, r *http.Request, ids v2DiagnosticIDs) {
	from, to, err := v2Range(r)
	if err != nil {
		piError(w, "", http.StatusBadRequest, "invalid_request_error", "Invalid time range")
		return
	}
	rows := make([]v2CredentialFailure, 0)
	for _, dead := range s.claudeDeadCredentials("") {
		if !v2DiagnosticWithin(dead.FirstSeen, from, to) {
			continue
		}
		accountID, err := ids.id(accounts.ProviderClaude, dead.Account)
		if err != nil {
			piError(w, "", http.StatusServiceUnavailable, "api_error", "Diagnostics identity lookup failed")
			return
		}
		rows = append(rows, v2CredentialFailure{
			AccountID: accountID, Kind: dead.Kind, Status: dead.Status,
			RequestID: dead.RequestID, Source: dead.Source, FirstSeen: dead.FirstSeen,
			LastOKAt: dead.LastOKAt,
		})
	}
	v2Page(w, r, rows)
}

func (s Server) v2DiagnosticCapacity(w http.ResponseWriter, r *http.Request, ids v2DiagnosticIDs) {
	labels := make(map[string]accounts.Account, len(ids.accounts))
	for _, account := range ids.accounts {
		if accountProviderOrCodex(account) == accounts.ProviderCodex {
			labels[account.ID] = account
		}
	}
	stats := s.codexCapacity
	if stats == nil {
		stats = newCodexCapacityStats()
	}
	report := stats.snapshot(labels)
	capacityAccounts := make([]v2CapacityAccount, 0, len(report.Accounts))
	for _, account := range report.Accounts {
		id, err := ids.id(accounts.ProviderCodex, account.ID)
		if err != nil {
			piError(w, "", http.StatusServiceUnavailable, "api_error", "Diagnostics identity lookup failed")
			return
		}
		capacityAccounts = append(capacityAccounts, v2CapacityAccount{
			ID: id, Last15m: account.Last15m, Last1h: account.Last1h, Last24h: account.Last24h,
			Streak: account.Streak, StreakEpisodes: account.StreakEpisodes,
			StreakSince: account.StreakSince, Persistent: account.Persistent,
			MarkedUntil: account.MarkedUntil, MarkTTL: account.MarkTTL,
			TaintedUntil: account.TaintedUntil, TaintCount: account.TaintCount,
			LastFailure: account.LastFailure, LastSuccess: account.LastSuccess,
			TotalFailures: account.TotalFailures, TotalEpisodes: account.TotalEpisodes,
			TotalSuccesses: account.TotalSuccesses,
		})
	}
	var events *v2CapacityEvents
	if s.codexCapacityEvents != nil {
		snapshot := s.codexCapacityEvents.snapshot()
		events = &v2CapacityEvents{Counts: snapshot.Counts, ClientVisible: make([]v2CapacityEvent, 0, len(snapshot.ClientVisible))}
		for _, event := range snapshot.ClientVisible {
			id, err := ids.id(accounts.ProviderCodex, event.Account)
			if err != nil {
				piError(w, "", http.StatusServiceUnavailable, "api_error", "Diagnostics identity lookup failed")
				return
			}
			events.ClientVisible = append(events.ClientVisible, v2CapacityEvent{
				Time: event.Time, Transport: event.Transport, Region: event.Region,
				AccountID: id, Model: event.Model, Tier: event.Tier,
				Outcome: event.Outcome, ClientRetryAdvised: event.ClientRetryAdvised,
				Attempts: event.Attempts,
			})
		}
	}
	writeJSON(w, map[string]any{"generated_at": report.GeneratedAt, "retry_window": report.RetryWindow,
		"persistent_rule": report.PersistentRule, "taint_rule": report.TaintRule,
		"accounts": capacityAccounts, "events": events})
}

func (s Server) v2DiagnosticPlacements(w http.ResponseWriter, r *http.Request, ids v2DiagnosticIDs) {
	snapshot := s.placementStats(r)
	for i := range snapshot.Accounts {
		id, err := ids.id(accounts.Provider(snapshot.Accounts[i].Provider), snapshot.Accounts[i].AccountID)
		if err != nil {
			piError(w, "", http.StatusServiceUnavailable, "api_error", "Diagnostics identity lookup failed")
			return
		}
		snapshot.Accounts[i].AccountID = id
	}
	for i := range snapshot.Pools {
		if snapshot.Pools[i].BusiestAccountID == "" {
			continue
		}
		id, err := ids.id(accounts.Provider(snapshot.Pools[i].Provider), snapshot.Pools[i].BusiestAccountID)
		if err != nil {
			piError(w, "", http.StatusServiceUnavailable, "api_error", "Diagnostics identity lookup failed")
			return
		}
		snapshot.Pools[i].BusiestAccountID = id
	}
	writeJSON(w, snapshot)
}

func (s Server) v2DiagnosticMetrics(w http.ResponseWriter, r *http.Request, ids v2DiagnosticIDs) {
	snapshot := s.placementStats(r)
	for i := range snapshot.Accounts {
		id, err := ids.id(accounts.Provider(snapshot.Accounts[i].Provider), snapshot.Accounts[i].AccountID)
		if err != nil {
			piError(w, "", http.StatusServiceUnavailable, "api_error", "Diagnostics identity lookup failed")
			return
		}
		snapshot.Accounts[i].AccountID = id
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(placementPrometheusText(snapshot)))
	s.Accounting.WritePrometheus(w)
}

func v2DiagnosticWithin(at, from, to time.Time) bool {
	return (from.IsZero() || !at.Before(from)) && (to.IsZero() || at.Before(to))
}
