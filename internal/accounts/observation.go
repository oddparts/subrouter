package accounts

import "time"

// ObservationMeta describes optional provider data, never serving permission.
// A failed attempt does not change when the last successful value was measured.
type ObservationMeta struct {
	State         string              `json:"state"`
	Source        string              `json:"source,omitempty"`
	ObservedAt    time.Time           `json:"observed_at,omitzero"`
	AttemptedAt   time.Time           `json:"attempted_at,omitzero"`
	NextAttemptAt time.Time           `json:"next_attempt_at,omitzero"`
	RetrySource   string              `json:"retry_source,omitempty"`
	Failure       *ObservationFailure `json:"failure,omitempty"`
}

const (
	ObservationFresh       = "fresh"
	ObservationStale       = "stale"
	ObservationCooldown    = "cooldown"
	ObservationPermission  = "permission_required"
	ObservationUnsupported = "unsupported"
	ObservationUnavailable = "unavailable"
	ObservationUnknown     = "unknown"
)

// ObservationFailure deliberately excludes raw response bodies and credentials.
type ObservationFailure struct {
	HTTPStatus int    `json:"http_status,omitempty"`
	Kind       string `json:"kind"`
	Code       string `json:"code,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
}

// ServingHold is evidence from request routing or admission, scoped to the
// affected account or model. Healthy optional telemetry cannot erase it.
type ServingHold struct {
	Reason string    `json:"reason"`
	Scope  string    `json:"scope"`
	Model  string    `json:"model,omitempty"`
	Until  time.Time `json:"until,omitzero"`
	Source string    `json:"source,omitempty"`
}
