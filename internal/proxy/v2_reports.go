package proxy

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
	"oddparts.dev/subrouter/internal/fsutil"
	"oddparts.dev/subrouter/session"
)

const (
	v2SessionReferencePrefix = "ses_"
	v2ReportDigestBytes      = 16
)

type v2ReportCoverage struct {
	Provider          string   `json:"provider,omitempty"`
	Source            string   `json:"source"`
	Unit              string   `json:"unit"`
	Resolution        string   `json:"resolution"`
	Available         bool     `json:"available"`
	OmittedDimensions []string `json:"omitted_dimensions"`
	UnreadableRecords int      `json:"unreadable_records,omitempty"`
}

func (s Server) v2Reports(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/v2/sessions":
		s.v2SessionList(w, r)
	case "/api/v2/usage/tokens", "/api/v2/usage/devices", "/api/v2/usage/costs":
		from, to, err := v2Range(r)
		if err != nil {
			piError(w, "", http.StatusBadRequest, "invalid_range", "Expected an RFC 3339 time range of at most 30 days")
			return
		}
		if r.URL.Path == "/api/v2/usage/costs" {
			s.v2CostReport(w, r, from, to)
			return
		}
		s.v2TokenReport(w, r, from, to, r.URL.Path == "/api/v2/usage/devices")
	default:
		s.v2ExactSession(w, r)
	}
}

func v2ReportMetadata(from, to time.Time, coverage ...v2ReportCoverage) map[string]any {
	partial := false
	for _, item := range coverage {
		partial = partial || !item.Available || item.UnreadableRecords > 0 || len(item.OmittedDimensions) > 0
	}
	return map[string]any{"from": from.UTC(), "to": to.UTC(), "coverage": coverage, "partial": partial}
}

type v2ReportAccountKey struct {
	pool accounts.Provider
	id   string
}

type v2ReportAccounts map[v2ReportAccountKey]accounts.Account

type v2ReportAccountReference struct {
	id   *string
	pool *string
}

func (s Server) v2ReportAccounts(ctx context.Context, ledger bool) v2ReportAccounts {
	list := s.accountListContext(ctx)
	out := make(v2ReportAccounts, len(list))
	for _, account := range list {
		id := account.ID
		if ledger {
			id = tokenUsageLabel(id, "unknown")
		}
		provider := accountProviderOrCodex(account)
		key := v2ReportAccountKey{accountProviderFor(provider), id}
		if previous, exists := out[key]; exists && (previous.ID != account.ID || previous.Provider != account.Provider) {
			// Ambiguous historical labels cannot be assigned to either account.
			out[key] = accounts.Account{}
			continue
		}
		out[key] = account
	}
	return out
}

func (s Server) v2ReportAccount(index v2ReportAccounts, provider accounts.Provider, label string) (v2ReportAccountReference, error) {
	row := index[v2ReportAccountKey{accountProviderFor(provider), label}]
	if row.ID == "" {
		return v2ReportAccountReference{}, nil
	}
	publicID, err := s.v2IDs.id(row)
	if err != nil {
		return v2ReportAccountReference{}, err
	}
	poolName := string(accountProviderOrCodex(row))
	return v2ReportAccountReference{id: &publicID, pool: &poolName}, nil
}

type v2LedgerUsage struct {
	Provider                 string           `json:"provider"`
	AccountID                *string          `json:"account_id"`
	Pool                     *string          `json:"pool"`
	Model                    string           `json:"model"`
	Source                   string           `json:"source"`
	Unit                     string           `json:"unit"`
	Requests                 int64            `json:"requests"`
	RequestsWithoutUsage     int64            `json:"requests_without_usage"`
	InputTokens              int64            `json:"input_tokens"`
	CachedInputTokens        int64            `json:"cached_input_tokens"`
	CacheWriteInputTokens    int64            `json:"cache_write_input_tokens"`
	OutputTokens             int64            `json:"output_tokens"`
	ReasoningOutputTokens    int64            `json:"reasoning_output_tokens"`
	AccountSwitches          int64            `json:"account_switches,omitempty"`
	AccountSwitchInputTokens int64            `json:"account_switch_input_tokens,omitempty"`
	AccountSwitchesInRequest int64            `json:"account_switches_in_request,omitempty"`
	UpstreamErrors           map[string]int64 `json:"upstream_errors,omitempty"`
}

type v2ReportTokens struct {
	v2LedgerUsage
	Hour               string           `json:"hour"`
	TTFBCount          int64            `json:"ttfb_count,omitempty"`
	TTFBSecondsSum     *float64         `json:"ttfb_seconds_sum,omitempty"`
	TTFBSecondsMax     *float64         `json:"ttfb_seconds_max,omitempty"`
	TTFBBuckets        []int64          `json:"ttfb_buckets,omitempty"`
	DurationCount      int64            `json:"duration_count,omitempty"`
	DurationSecondsSum *float64         `json:"duration_seconds_sum,omitempty"`
	DurationSecondsMax *float64         `json:"duration_seconds_max,omitempty"`
	DurationBuckets    []int64          `json:"duration_buckets,omitempty"`
	StopReasons        map[string]int64 `json:"stop_reasons,omitempty"`
}

type v2ReportDevice struct {
	v2LedgerUsage
	DeviceID  *string `json:"device_id"`
	FirstHour string  `json:"first_hour"`
	LastHour  string  `json:"last_hour"`
}

func v2ReportFilter(filter string, value *string) bool {
	return filter == "" || value != nil && filter == *value
}

func (s Server) v2TokenReport(w http.ResponseWriter, r *http.Request, from, to time.Time, devices bool) {
	rows, err := s.TokenUsage.Rows(from)
	if err != nil {
		piError(w, "", http.StatusInternalServerError, "report_unavailable", "Token usage could not be read")
		return
	}
	query := r.URL.Query()
	accountFilter, poolFilter, modelFilter := query.Get("account_id"), query.Get("pool"), query.Get("model")
	index := s.v2ReportAccounts(r.Context(), true)
	publicAccounts := make(map[v2ReportAccountKey]v2ReportAccountReference)
	missingAccount, missingPool, missingModel, missingDevice := false, false, false, false
	coverage := v2ReportCoverage{
		Source: "token_ledger", Unit: "token", Resolution: "hour",
		Available: s.TokenUsage != nil, OmittedDimensions: []string{},
	}
	var deviceInputs []TokenUsageRow
	var tokens []v2ReportTokens
	var bucket tokenUsageKey
	var total tokenUsageCounts
	appendBucket := func() {
		if total.zero() {
			return
		}
		public := publicAccounts[v2ReportAccountKey{accounts.Provider(bucket.Provider), bucket.AccountID}]
		report := v2ReportTokens{
			v2LedgerUsage: v2LedgerUsage{
				Provider: bucket.Provider, Model: bucket.Model, AccountID: public.id, Pool: public.pool, Source: coverage.Source, Unit: coverage.Unit,
				Requests: total.Requests, RequestsWithoutUsage: total.RequestsWithoutUsage,
				InputTokens: total.InputTokens, CachedInputTokens: total.CachedInputTokens, CacheWriteInputTokens: total.CacheWriteInputTokens,
				OutputTokens: total.OutputTokens, ReasoningOutputTokens: total.ReasoningOutputTokens,
				AccountSwitches: total.AccountSwitches, AccountSwitchInputTokens: total.AccountSwitchInputTokens,
				AccountSwitchesInRequest: total.AccountSwitchesInRequest, UpstreamErrors: total.UpstreamErrors,
			},
			Hour:      time.Unix(bucket.Hour, 0).UTC().Format(time.RFC3339),
			TTFBCount: total.TTFB.Count, DurationCount: total.Duration.Count, StopReasons: total.StopReasons,
		}
		if total.TTFB.Count > 0 {
			sum, maximum := float64(total.TTFB.SumMs)/1000, float64(total.TTFB.MaxMs)/1000
			report.TTFBSecondsSum, report.TTFBSecondsMax = &sum, &maximum
			report.TTFBBuckets = total.TTFB.bucketSlice()
		}
		if total.Duration.Count > 0 {
			sum, maximum := float64(total.Duration.SumMs)/1000, float64(total.Duration.MaxMs)/1000
			report.DurationSecondsSum, report.DurationSecondsMax = &sum, &maximum
			report.DurationBuckets = total.Duration.bucketSlice()
		}
		tokens = append(tokens, report)
	}
	for _, row := range rows {
		key, counts, valid := tokenUsageKeyForRow(row)
		hour := time.Unix(key.Hour, 0)
		if !valid || hour.Before(from) || !hour.Before(to) {
			continue
		}
		accountKey := v2ReportAccountKey{accounts.Provider(row.Provider), row.AccountID}
		public, cached := publicAccounts[accountKey]
		if !cached {
			if row.AccountID != tokenUsageFallbackAccount && row.AccountID != "unknown" {
				public, err = s.v2ReportAccount(index, accountKey.pool, accountKey.id)
				if err != nil {
					piError(w, "", http.StatusInternalServerError, "identity_unavailable", "Account references could not be read")
					return
				}
			}
			publicAccounts[accountKey] = public
		}
		missingAccount = missingAccount || public.id == nil
		missingPool = missingPool || public.pool == nil
		missingModel = missingModel || row.Model == "unknown" || row.Model == tokenUsageOverflowLabel
		missingDevice = missingDevice || row.Client == tokenUsageUnknownClient || row.Client == tokenUsageOverflowLabel || row.Client == ""
		if !v2ReportFilter(accountFilter, public.id) || !v2ReportFilter(poolFilter, public.pool) ||
			modelFilter != "" && modelFilter != row.Model {
			continue
		}
		if devices {
			deviceInputs = append(deviceInputs, row)
			continue
		}
		key.Client = ""
		// Rows are sorted with client last, so each token bucket is contiguous.
		if key != bucket {
			appendBucket()
			bucket = key
			total = tokenUsageCounts{}
		}
		total.add(counts)
	}
	for _, dimension := range []struct {
		name    string
		missing bool
	}{
		{"account_id", missingAccount}, {"pool", missingPool}, {"model", missingModel},
		{"device_id", devices && missingDevice},
	} {
		if dimension.missing {
			coverage.OmittedDimensions = append(coverage.OmittedDimensions, dimension.name)
		}
	}
	metadata := v2ReportMetadata(from, to, coverage)
	if !from.Equal(from.Truncate(time.Hour)) || !to.Equal(to.Truncate(time.Hour)) {
		metadata["partial"] = true
	}
	if devices {
		out := make([]v2ReportDevice, 0)
		for _, row := range aggregateDeviceUsage(deviceInputs) {
			public := publicAccounts[v2ReportAccountKey{accounts.Provider(row.Provider), row.AccountID}]
			item := v2ReportDevice{
				v2LedgerUsage: v2LedgerUsage{
					Provider: row.Provider, Model: row.Model, AccountID: public.id, Pool: public.pool, Source: coverage.Source, Unit: coverage.Unit,
					Requests: row.Requests, RequestsWithoutUsage: row.RequestsWithoutUsage,
					InputTokens: row.InputTokens, CachedInputTokens: row.CachedInputTokens, CacheWriteInputTokens: row.CacheWriteInputTokens,
					OutputTokens: row.OutputTokens, ReasoningOutputTokens: row.ReasoningOutputTokens,
					AccountSwitches: row.AccountSwitches, AccountSwitchInputTokens: row.AccountSwitchInputTokens,
					AccountSwitchesInRequest: row.AccountSwitchesInRequest, UpstreamErrors: row.UpstreamErrors,
				},
				FirstHour: row.FirstHour, LastHour: row.LastHour,
			}
			if row.Client != tokenUsageUnknownClient && row.Client != tokenUsageOverflowLabel && row.Client != "" {
				deviceID, err := s.v2IDs.reportReference("dev_", row.Client)
				if err != nil {
					piError(w, "", http.StatusInternalServerError, "identity_unavailable", "Device references could not be read")
					return
				}
				item.DeviceID = &deviceID
			}
			out = append(out, item)
		}
		v2Page(w, r, out, metadata)
		return
	}
	appendBucket()
	bounds := make([]float64, len(TokenUsageLatencyBoundsMs))
	for i, millis := range TokenUsageLatencyBoundsMs {
		bounds[i] = float64(millis) / 1000
	}
	metadata["latency_bucket_bounds_seconds"] = bounds
	v2Page(w, r, tokens, metadata)
}

type v2SessionAssignment struct {
	Agent      string     `json:"agent"`
	SessionID  string     `json:"session_id"`
	AccountID  *string    `json:"account_id"`
	Active     bool       `json:"active"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

func (s Server) v2Assignment(index v2ReportAccounts, row session.Assignment) (v2SessionAssignment, error) {
	provider := providerForStoredSession(row.AgentType)
	if provider == accounts.ProviderQwen && index[v2ReportAccountKey{provider, row.AccountID}].ID == "" {
		token := index[v2ReportAccountKey{accounts.ProviderQwenToken, row.AccountID}]
		oauth := index[v2ReportAccountKey{accounts.ProviderQwenOAuth, row.AccountID}]
		switch {
		case token.ID != "" && oauth.ID == "":
			provider = accounts.ProviderQwenToken
		case token.ID == "" && oauth.ID != "":
			provider = accounts.ProviderQwenOAuth
		}
	}
	account, err := s.v2ReportAccount(index, provider, row.AccountID)
	if err != nil {
		return v2SessionAssignment{}, err
	}
	ref, err := s.v2SessionReference(row)
	if err != nil {
		return v2SessionAssignment{}, err
	}
	return v2SessionAssignment{
		Agent: row.AgentType, SessionID: ref, AccountID: account.id,
		Active: s.activeSession(row.AgentType, row.SessionID), LastUsedAt: piTimestamp(s.Sessions.LastUsed(row)),
	}, nil
}

func (s Server) v2SessionReference(row session.Assignment) (string, error) {
	return s.v2IDs.reportReference(v2SessionReferencePrefix, session.ScopedSessionKey(row.AgentType, row.SessionID))
}

func (s Server) v2SessionList(w http.ResponseWriter, r *http.Request) {
	out := make([]v2SessionAssignment, 0)
	if s.Sessions == nil {
		v2Page(w, r, out)
		return
	}
	query := r.URL.Query()
	agent := session.NormalizeAgentType(query.Get("agent"))
	if query.Get("agent") != "" && agent == "" {
		piError(w, "", http.StatusBadRequest, "invalid_agent", "Invalid agent")
		return
	}
	accountID := query.Get("account_id")
	index := s.v2ReportAccounts(r.Context(), false)
	for _, row := range s.Sessions.All() {
		if agent != "" && agent != row.AgentType {
			continue
		}
		view, err := s.v2Assignment(index, row)
		if err != nil {
			piError(w, "", http.StatusInternalServerError, "identity_unavailable", "Session references could not be read")
			return
		}
		if v2ReportFilter(accountID, view.AccountID) {
			out = append(out, view)
		}
	}
	slices.SortFunc(out, func(a, b v2SessionAssignment) int {
		if a.LastUsedAt != nil && b.LastUsedAt != nil {
			if byTime := b.LastUsedAt.Compare(*a.LastUsedAt); byTime != 0 {
				return byTime
			}
		} else if a.LastUsedAt != nil {
			return -1
		} else if b.LastUsedAt != nil {
			return 1
		}
		return strings.Compare(a.SessionID, b.SessionID)
	})
	v2Page(w, r, out)
}

func (s Server) v2FindSession(agent, id string) (session.Assignment, bool, error) {
	if s.Sessions == nil {
		return session.Assignment{}, false, nil
	}
	// An opaque reference names the exact assignment even when a client
	// has independently chosen the same string for a raw session ID.
	if strings.HasPrefix(id, v2SessionReferencePrefix) &&
		len(id) == len(v2SessionReferencePrefix)+base64.RawURLEncoding.EncodedLen(v2ReportDigestBytes) {
		for _, row := range s.Sessions.All() {
			if agent != row.AgentType {
				continue
			}
			ref, err := s.v2SessionReference(row)
			if err != nil || ref == id {
				return row, ref == id, err
			}
		}
	}
	row, found := s.Sessions.Get(agent, id)
	return row, found, nil
}

func (s Server) v2ExactSession(w http.ResponseWriter, r *http.Request) {
	agent := session.NormalizeAgentType(r.PathValue("agent"))
	id := r.PathValue("session_id")
	if agent == "" || id == "" {
		piError(w, "", http.StatusBadRequest, "invalid_session", "Agent and session ID are required")
		return
	}
	row, found, err := s.v2FindSession(agent, id)
	switch {
	case err != nil:
		piError(w, "", http.StatusInternalServerError, "identity_unavailable", "Session references could not be read")
	case !found:
		piError(w, "", http.StatusNotFound, "session_not_found", "Session assignment not found")
	case r.Method == http.MethodDelete:
		deleted, err := s.Sessions.Delete(row.AgentType, row.SessionID)
		if err != nil {
			piError(w, "", http.StatusInternalServerError, "session_delete_failed", "Session assignment could not be deleted")
		} else if !deleted {
			piError(w, "", http.StatusNotFound, "session_not_found", "Session assignment not found")
		} else {
			writeJSON(w, map[string]bool{"deleted": true})
		}
	default:
		view, err := s.v2Assignment(s.v2ReportAccounts(r.Context(), false), row)
		if err != nil {
			piError(w, "", http.StatusInternalServerError, "identity_unavailable", "Session references could not be read")
			return
		}
		writeJSON(w, view)
	}
}

func (s *v2Identities) reportReference(prefix, value string) (string, error) {
	if s == nil {
		return "", errors.New("v2 identity store is unavailable")
	}
	key, err := s.reportReferenceKey()
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(prefix))
	mac.Write([]byte(value))
	return prefix + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:v2ReportDigestBytes]), nil
}

func (s *v2Identities) reportReferenceKey() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reportKey != nil {
		return s.reportKey, nil
	}
	if s.dir == "" {
		s.reportKey = make([]byte, 32)
		rand.Read(s.reportKey)
		return s.reportKey, nil
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(s.dir, v2IdentityLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if locked, err := lockAdmissionFile(lock, true, false); err != nil || !locked {
		return nil, errors.New("could not lock v2 identities")
	}
	path := filepath.Join(s.dir, ".v2-report-key")
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, 32)
		rand.Read(key)
		err = fsutil.WriteFileAtomic(path, key, 0o600)
	}
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("invalid v2 report identity key")
	}
	s.reportKey = key
	return s.reportKey, nil
}
