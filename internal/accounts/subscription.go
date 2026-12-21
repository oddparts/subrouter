package accounts

import "time"

type SubscriptionInfo struct {
	Source        string    `json:"source"`
	ObservedAt    time.Time `json:"observed_at,omitzero"`
	Status        string    `json:"status,omitempty"`
	StartsAt      time.Time `json:"starts_at,omitzero"`
	RenewsAt      time.Time `json:"renews_at,omitzero"`
	ExpiresAt     time.Time `json:"expires_at,omitzero"`
	TrialEndsAt   time.Time `json:"trial_ends_at,omitzero"`
	RenewsOn      string    `json:"renews_on,omitempty"`
	ExpiresOn     string    `json:"expires_on,omitempty"`
	AutoRenews    *bool     `json:"auto_renews,omitempty"`
	BillingPeriod string    `json:"billing_period,omitempty"`
	Currency      string    `json:"currency,omitempty"`
	BillingType   string    `json:"billing_type,omitempty"`
}
