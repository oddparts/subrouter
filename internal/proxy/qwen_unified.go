package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

// Selection uses a provider family; quota observations belong to the selected
// backend. Existing saved account identities remain authoritative.
func (s Server) selectedAccountProvider(ctx context.Context, provider accounts.Provider, id string) accounts.Provider {
	if provider != accounts.ProviderQwen {
		return provider
	}
	for _, candidate := range s.accountListContext(ctx) {
		if candidate.ID == id && candidate.Provider.Family() == provider {
			return accountProviderFor(candidate.Provider)
		}
	}
	return provider
}

type qwenErrorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Type    string `json:"type"`
		Message string `json:"message"`
		Quota   struct {
			ResetAt int64 `json:"reset_at"`
		} `json:"quota"`
	} `json:"error"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func qwenErrorFromResponse(response *http.Response) (qwenErrorEnvelope, error) {
	var payload qwenErrorEnvelope
	if response == nil || response.Body == nil || !responseStatusCanExhaust(response.StatusCode) {
		return payload, nil
	}
	body := response.Body
	prefix, err := io.ReadAll(io.LimitReader(body, usageLimitInspectMaxBytes+1))
	response.Body = prefixReadCloser{Reader: io.MultiReader(bytes.NewReader(prefix), body), Closer: body}
	if err != nil {
		return payload, err
	}
	if int64(len(prefix)) <= usageLimitInspectMaxBytes {
		if json.Unmarshal(qwenErrorJSON(prefix), &payload) != nil {
			return qwenErrorEnvelope{}, nil
		}
	}
	return payload, nil
}

// Only explicit model-entitlement failures may try another Qwen backend.
// Invalid parameters and context limits must reach the client unchanged.
func responseQwenModelCapabilityFailure(response *http.Response) (bool, error) {
	if response == nil || (response.StatusCode != 400 && response.StatusCode != 403 && response.StatusCode != 404) {
		return false, nil
	}
	payload, err := qwenErrorFromResponse(response)
	if err != nil {
		return false, err
	}
	for _, code := range []string{payload.Error.Code, payload.Error.Type, payload.Code} {
		switch strings.ToLower(code) {
		case "model_not_found", "model_not_supported", "unsupported_model", "accessdenied.unpurchased":
			return true, nil
		}
	}
	return false, nil
}

func (p qwenErrorEnvelope) quotaFailure() bool {
	switch strings.ToLower(p.Error.Code) {
	case "insufficient_quota", "quota_exceeded", "usage_limit_reached":
		return true
	}
	return false
}

// modelStudioProvider is a key on Alibaba Model Studio (Coding Plan or Token
// Plan); qwen.ai subscriptions keep their own quota codes.
func modelStudioProvider(provider accounts.Provider) bool {
	return provider == accounts.ProviderQwen || provider == accounts.ProviderQwenToken || provider == accounts.ProviderQwenAnthropic
}

// Model Studio also says "allocated quota exceeded" for per-minute, rate and
// concurrency throttles; only a 5-hour, weekly or monthly window, or the free
// quota, is spent quota.
var (
	modelStudioAllocatedQuota = regexp.MustCompile(`(?i)allocated quota`)
	modelStudioQuotaWindow    = regexp.MustCompile(`(?i)\b(hour|week|month|free)\b[^.]{0,20}allocated quota|allocated quota[^.]{0,40}\b(hour|week|month)`)
)

func (p qwenErrorEnvelope) codes() []string {
	return []string{strings.ToLower(p.Error.Code), strings.ToLower(p.Error.Type), strings.ToLower(p.Code)}
}

func (p qwenErrorEnvelope) message() string { return p.Error.Message + " " + p.Message }

// quotaWindow is what a Model Studio error says is spent: "hour", "week", "month" or "free".
func (p qwenErrorEnvelope) quotaWindow() string {
	if slices.Contains(p.codes(), "allocationquota.freetieronly") {
		return "free"
	}
	m := modelStudioQuotaWindow.FindStringSubmatch(p.message())
	if m == nil {
		return ""
	}
	return strings.ToLower(m[1] + m[2])
}

func (p qwenErrorEnvelope) quotaFailureFor(provider accounts.Provider) bool {
	if !modelStudioProvider(provider) {
		return p.quotaFailure()
	}
	if p.Error.Quota.ResetAt > 0 || p.quotaWindow() != "" {
		return true
	}
	for _, code := range p.codes() {
		switch code {
		case "commoditynotpurchased", "prepaidbilloverdue", "postpaidbilloverdue", "budgetlimitexceeded", "quota_exceeded", "usage_limit_reached":
			return true
		}
	}
	return false
}

// Model Studio's rate, burst, concurrency and serving-overload limits recover
// on retry, usually within a minute; they say nothing about the key's quota.
// The Token Plan's Anthropic endpoint may use Anthropic's error types.
func (p qwenErrorEnvelope) transientThrottle() bool {
	for _, code := range p.codes() {
		switch code {
		case "throttling", "throttling.ratequota", "limitrequests", "limit_requests", "throttling.burstrate", "limit_burst_rate",
			"throttling.concurrency", "rate_limit_exceeded", "throttling.resourceexhausted", "throttling.serviceoverloaded",
			"throttling.allocationquota", "insufficient_quota", "rate_limit_error", "overloaded_error":
			return true
		}
	}
	return modelStudioAllocatedQuota.MatchString(p.message())
}

// modelStudioQuotaExpiry is when to look at a spent window again. The 5-hour
// window may have started hours ago, so recheck it every 30 minutes; the week
// resets Monday 00:00 UTC+8; the month's renewal day is not in the body, so
// recheck daily. A spent free quota does not come back.
func modelStudioQuotaExpiry(window string, now time.Time) (time.Time, bool) {
	switch window {
	case "hour":
		return now.Add(30 * time.Minute), true
	case "week":
		local := now.In(time.FixedZone("UTC+8", 8*60*60))
		midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
		days := (8 - int(midnight.Weekday())) % 7
		if days == 0 {
			days = 7
		}
		return midnight.AddDate(0, 0, days), true
	case "month":
		return now.Add(24 * time.Hour), true
	case "free":
		return now.Add(8 * 24 * time.Hour), true
	}
	return time.Time{}, false
}

// qwenErrorJSON returns the first SSE data line of an error body Model Studio
// sent as an event stream, or the body itself.
func qwenErrorJSON(body []byte) []byte {
	for _, line := range bytes.Split(body, []byte("\n")) {
		if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:")); ok {
			return bytes.TrimSpace(data)
		}
	}
	return body
}

// Qwen.ai reports exhausted subscription credits as 402 insufficient_quota.
// A billing status without this account-quota evidence is not safe to replay.
func responseQwenQuotaFailure(response *http.Response, provider accounts.Provider) (bool, error) {
	payload, err := qwenErrorFromResponse(response)
	return payload.quotaFailureFor(provider), err
}

// A throttle 429 may try another key but must not hold this one out.
func responseQwenTransientThrottle(response *http.Response) (bool, error) {
	if response == nil || response.StatusCode != http.StatusTooManyRequests {
		return false, nil
	}
	payload, err := qwenErrorFromResponse(response)
	return payload.transientThrottle(), err
}

func qwenQuotaExpiry(provider accounts.Provider, body []byte, now time.Time) (time.Time, bool) {
	var payload qwenErrorEnvelope
	if json.Unmarshal(qwenErrorJSON(body), &payload) != nil || !payload.quotaFailureFor(provider) {
		return time.Time{}, false
	}
	if payload.Error.Quota.ResetAt <= 0 {
		if !modelStudioProvider(provider) {
			return time.Time{}, false
		}
		return modelStudioQuotaExpiry(payload.quotaWindow(), now)
	}
	until := time.Unix(payload.Error.Quota.ResetAt, 0)
	if until.Before(now.Add(time.Minute)) {
		until = now.Add(time.Minute)
	}
	if until.After(now.Add(8 * 24 * time.Hour)) {
		until = now.Add(8 * 24 * time.Hour)
	}
	return until, true
}

func qwenQuotaFailureJSON(provider accounts.Provider, body []byte) bool {
	var payload qwenErrorEnvelope
	return json.Unmarshal(qwenErrorJSON(body), &payload) == nil && payload.quotaFailureFor(provider)
}
