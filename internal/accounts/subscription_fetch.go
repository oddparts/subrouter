package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type SubscriptionHTTPError struct {
	StatusCode int
	Challenge  bool
}

func (e *SubscriptionHTTPError) Error() string {
	return fmt.Sprintf("subscription metadata HTTP %d", e.StatusCode)
}

func FetchSubscriptionMetadata(ctx context.Context, client *http.Client, account Account) (SubscriptionInfo, error) {
	if account.AuthMode != AuthModeOAuth || account.Token == "" {
		return SubscriptionInfo{}, errors.New("subscription metadata requires OAuth")
	}
	method, endpoint := http.MethodGet, ""
	switch account.Provider {
	case ProviderCodex:
		if account.AccountID == "" {
			return SubscriptionInfo{}, errors.New("subscription workspace is missing")
		}
		endpoint = "https://chatgpt.com/backend-api/accounts/check/v5"
	case ProviderClaude:
		endpoint = "https://api.anthropic.com/api/oauth/profile"
	case ProviderKimi:
		method, endpoint = http.MethodPost, "https://www.kimi.com/apiv2/kimi.gateway.membership.v2.MembershipService/GetSubscription"
	default:
		return SubscriptionInfo{}, errors.New("subscription metadata is unsupported")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var body io.Reader
	if method == http.MethodPost {
		body = bytes.NewBufferString("{}")
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return SubscriptionInfo{}, errors.New("subscription request could not be created")
	}
	request.Header.Set("Authorization", account.AuthorizationHeader())
	request.Header.Set("Accept", "application/json")
	if account.Provider == ProviderClaude {
		request.Header.Set("anthropic-beta", "oauth-2025-04-20")
	}
	if account.Provider == ProviderCodex {
		request.Header.Set("ChatGPT-Account-ID", account.AccountID)
	}
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Connect-Protocol-Version", "1")
	}
	bounded := http.Client{}
	if client != nil {
		bounded = *client
	}
	bounded.Jar = nil
	bounded.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := bounded.Do(request)
	if err != nil {
		return SubscriptionInfo{}, errors.New("subscription metadata request failed")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests {
		return SubscriptionInfo{}, &CodexUsageThrottleError{Status: "429 Too Many Requests", RetryAt: codexUsageRetryAfter(response.Header.Get("Retry-After"), time.Now())}
	}
	if response.StatusCode != http.StatusOK {
		return SubscriptionInfo{}, &SubscriptionHTTPError{StatusCode: response.StatusCode, Challenge: response.Header.Get("cf-mitigated") == "challenge"}
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil || len(payload) > 1<<20 {
		return SubscriptionInfo{}, errors.New("subscription metadata response could not be read")
	}
	var info SubscriptionInfo
	switch account.Provider {
	case ProviderCodex:
		info, err = parseCodexSubscription(payload, account.AccountID)
	case ProviderClaude:
		info, err = parseClaudeSubscription(payload)
	case ProviderKimi:
		info, err = parseKimiSubscription(payload)
	}
	if err != nil {
		return SubscriptionInfo{}, err
	}
	info.ObservedAt = time.Now().UTC()
	return info, nil
}

func subscriptionTime(value string, calendar bool) (time.Time, string, error) {
	if value == "" {
		return time.Time{}, "", nil
	}
	if calendar && len(value) == 10 {
		date, err := time.Parse("2006-01-02", value)
		if err == nil && date.Format("2006-01-02") == value {
			return time.Time{}, value, nil
		}
	}
	date, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, "", errors.New("invalid subscription date")
	}
	return date.UTC(), "", nil
}

func subscriptionEnum(value string, allowed ...string) string {
	for _, candidate := range allowed {
		if value == candidate {
			return value
		}
	}
	return ""
}

func parseCodexSubscription(body []byte, workspace string) (SubscriptionInfo, error) {
	type details struct {
		Active    *bool  `json:"has_active_subscription"`
		RenewsAt  string `json:"renews_at"`
		ExpiresAt string `json:"expires_at"`
		Period    string `json:"billing_period"`
		Currency  string `json:"billing_currency"`
	}
	var payload struct {
		Accounts map[string]struct {
			Account struct {
				ID string `json:"account_id"`
			} `json:"account"`
			Subscription *details `json:"subscription"`
			Entitlement  *details `json:"entitlement"`
			Last         struct {
				WillRenew *bool `json:"will_renew"`
			} `json:"last_active_subscription"`
		} `json:"accounts"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return SubscriptionInfo{}, errors.New("invalid subscription response")
	}
	entry, ok := payload.Accounts[workspace]
	if !ok || entry.Account.ID != workspace {
		return SubscriptionInfo{}, errors.New("subscription workspace did not match")
	}
	detail := entry.Subscription
	if detail == nil {
		detail = entry.Entitlement
	}
	if detail == nil {
		return SubscriptionInfo{}, errors.New("subscription fields were not reported")
	}
	info := SubscriptionInfo{Source: "chatgpt_account", AutoRenews: entry.Last.WillRenew}
	if detail.Active != nil {
		info.Status = "inactive"
		if *detail.Active {
			info.Status = "active"
		}
	}
	var err error
	info.RenewsAt, info.RenewsOn, err = subscriptionTime(detail.RenewsAt, true)
	if err != nil {
		return SubscriptionInfo{}, err
	}
	info.ExpiresAt, info.ExpiresOn, err = subscriptionTime(detail.ExpiresAt, true)
	if err != nil {
		return SubscriptionInfo{}, err
	}
	if info.AutoRenews != nil && !*info.AutoRenews {
		info.RenewsAt, info.RenewsOn = time.Time{}, ""
	}
	info.BillingPeriod = subscriptionEnum(strings.ToLower(detail.Period), "monthly", "annual", "yearly", "weekly", "month", "year", "week")
	currency := strings.ToUpper(detail.Currency)
	if len(currency) == 3 && currency[0] >= 'A' && currency[0] <= 'Z' && currency[1] >= 'A' && currency[1] <= 'Z' && currency[2] >= 'A' && currency[2] <= 'Z' {
		info.Currency = currency
	}
	return info, nil
}

func parseClaudeSubscription(body []byte) (SubscriptionInfo, error) {
	var payload struct {
		Account struct {
			UUID string `json:"uuid"`
		} `json:"account"`
		Organization struct {
			UUID        string `json:"uuid"`
			Status      string `json:"subscription_status"`
			Created     string `json:"subscription_created_at"`
			TrialEnd    string `json:"claude_code_trial_ends_at"`
			BillingType string `json:"billing_type"`
		} `json:"organization"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.Account.UUID == "" || payload.Organization.UUID == "" {
		return SubscriptionInfo{}, errors.New("invalid subscription profile")
	}
	info := SubscriptionInfo{Source: "claude_oauth_profile"}
	org := payload.Organization
	info.Status = subscriptionEnum(org.Status, "active", "inactive", "trialing", "canceled", "cancelled", "past_due", "unpaid", "paused")
	info.BillingType = subscriptionEnum(org.BillingType, "stripe_subscription", "enterprise", "invoice", "free", "apple_subscription", "google_subscription")
	var err error
	info.StartsAt, _, err = subscriptionTime(org.Created, false)
	if err != nil {
		return SubscriptionInfo{}, err
	}
	info.TrialEndsAt, _, err = subscriptionTime(org.TrialEnd, false)
	if err != nil {
		return SubscriptionInfo{}, err
	}
	return info, nil
}

func parseKimiSubscription(body []byte) (SubscriptionInfo, error) {
	var payload struct {
		Subscription *struct {
			Active *bool  `json:"active"`
			Start  string `json:"currentStartTime"`
			End    string `json:"currentEndTime"`
			Next   string `json:"nextBillingTime"`
		} `json:"subscription"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.Subscription == nil {
		return SubscriptionInfo{}, errors.New("invalid membership response")
	}
	info := SubscriptionInfo{Source: "kimi_membership"}
	sub := payload.Subscription
	if sub.Active != nil {
		info.Status = "inactive"
		if *sub.Active {
			info.Status = "active"
		}
	}
	var err error
	info.StartsAt, _, err = subscriptionTime(sub.Start, false)
	if err != nil {
		return SubscriptionInfo{}, err
	}
	info.ExpiresAt, info.ExpiresOn, err = subscriptionTime(sub.End, true)
	if err != nil {
		return SubscriptionInfo{}, err
	}
	info.RenewsAt, info.RenewsOn, err = subscriptionTime(sub.Next, true)
	if err != nil {
		return SubscriptionInfo{}, err
	}
	return info, nil
}
