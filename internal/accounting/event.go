// Package accounting exports content-free evidence of model usage.
package accounting

import "time"

type Event struct {
	SchemaVersion       int       `json:"schema_version"`
	ID                  string    `json:"event_id"`
	Type                string    `json:"type"`
	SourceID            string    `json:"source_id"`
	PoolID              string    `json:"pool_id"`
	ObservedAt          time.Time `json:"observed_at"`
	CommittedAt         time.Time `json:"committed_at"`
	KeyID               string    `json:"key_id,omitempty"`
	RequestID           string    `json:"request_id,omitempty"`
	ConnectionID        string    `json:"connection_id,omitempty"`
	SessionRef          string    `json:"session_ref,omitempty"`
	SessionSource       string    `json:"session_source,omitempty"`
	ClientRequestRef    string    `json:"client_request_ref,omitempty"`
	TraceID             string    `json:"trace_id,omitempty"`
	ParentSpanID        string    `json:"parent_span_id,omitempty"`
	AccountID           string    `json:"account_id,omitempty"`
	Provider            string    `json:"provider,omitempty"`
	Model               string    `json:"model,omitempty"`
	RequestedModel      string    `json:"requested_model,omitempty"`
	Protocol            string    `json:"protocol,omitempty"`
	AttemptID           string    `json:"attempt_id,omitempty"`
	Attempt             int       `json:"attempt,omitempty"`
	ProviderResponseRef string    `json:"provider_response_ref,omitempty"`
	ProviderRequestRef  string    `json:"provider_request_ref,omitempty"`
	Outcome             string    `json:"outcome,omitempty"`
	Reason              string    `json:"reason,omitempty"`
	Status              int       `json:"status,omitempty"`
	DurationMS          *int64    `json:"duration_ms,omitempty"`
	TTFBMS              *int64    `json:"ttfb_ms,omitempty"`
	CountRule           string    `json:"count_rule,omitempty"`
	BucketStart         time.Time `json:"bucket_start,omitzero"`
	MissingUsage        bool      `json:"missing_usage,omitempty"`
	Complete            *bool     `json:"complete,omitempty"`
	Usage               *Usage    `json:"usage,omitempty"`
	Cost                *Cost     `json:"cost,omitempty"`
	Quota               *Quota    `json:"quota,omitempty"`
	Counts              int       `json:"counted_calls,omitempty"`
}

type Usage struct {
	Input        *int64 `json:"input_tokens"`
	Cached       *int64 `json:"cached_input_tokens"`
	CacheWrite   *int64 `json:"cache_write_input_tokens"`
	CacheWrite5m *int64 `json:"cache_write_5m_input_tokens"`
	CacheWrite1h *int64 `json:"cache_write_1h_input_tokens"`
	Output       *int64 `json:"output_tokens"`
	Reasoning    *int64 `json:"reasoning_output_tokens"`
}

type Cost struct {
	Kind   string  `json:"kind"`
	Debits []Debit `json:"debits"`
}

type Debit struct {
	WindowID     string `json:"window_id,omitempty"`
	Unit         string `json:"unit"`
	Amount       string `json:"amount"`
	Source       string `json:"source"`
	RateRevision string `json:"rate_revision,omitempty"`
	Samples      int    `json:"samples,omitempty"`
	Confidence   string `json:"confidence,omitempty"`
}

type Quota struct {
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
