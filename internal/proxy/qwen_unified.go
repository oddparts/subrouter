package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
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

// Model Studio also uses "allocated quota exceeded" for short throttles.
var modelStudioQuotaWindow = regexp.MustCompile(`(?i)\b(hour|week|month|free)\b[^.]{0,20}allocated quota|allocated quota[^.]{0,40}\b(hour|week|month)`)

func (p qwenErrorEnvelope) codes() []string {
	return []string{strings.ToLower(p.Error.Code), strings.ToLower(p.Error.Type), strings.ToLower(p.Code)}
}

func (p qwenErrorEnvelope) message() string { return p.Error.Message + " " + p.Message }

func (p qwenErrorEnvelope) modelFreeTierSpent() bool {
	return slices.Contains(p.codes(), "allocationquota.freetieronly")
}

// quotaWindow is what a Model Studio error says is spent: "hour", "week", "month" or "free".
func (p qwenErrorEnvelope) quotaWindow() string {
	if p.modelFreeTierSpent() {
		return "free"
	}
	message := p.message()
	if slices.Contains(p.codes(), "insufficient_quota") && strings.Contains(strings.ToLower(message), "token-plan 1-month quota has been exhausted") {
		return "month"
	}
	m := modelStudioQuotaWindow.FindStringSubmatch(message)
	if m == nil {
		return ""
	}
	return strings.ToLower(m[1] + m[2])
}

func (p qwenErrorEnvelope) quotaFailureFor(provider accounts.Provider) bool {
	if !qwenPlanProvider(provider) {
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

// Weekly quota resets Monday at midnight UTC+8. Hour and month waits
// provide a recheck when the provider gives no deadline.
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

type qwenQuotaHold struct {
	until         time.Time
	monthly       bool
	authoritative bool
}

const modelStudioMonthlyQuotaMax = 31 * 24 * time.Hour

func modelStudioMonthlyRetryAfter(header http.Header, now time.Time) time.Time {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if seconds, err := strconv.ParseUint(raw, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		if seconds == 0 {
			return time.Time{}
		}
		return now.Add(time.Duration(min(seconds, uint64(modelStudioMonthlyQuotaMax/time.Second))) * time.Second)
	}
	until, err := http.ParseTime(raw)
	if err != nil || !until.After(now) {
		return time.Time{}
	}
	if maximum := now.Add(modelStudioMonthlyQuotaMax); until.After(maximum) {
		return maximum
	}
	return until
}

func qwenQuotaExpiry(provider accounts.Provider, header http.Header, body []byte, now time.Time) (qwenQuotaHold, bool) {
	var payload qwenErrorEnvelope
	if json.Unmarshal(qwenErrorJSON(body), &payload) != nil || !payload.quotaFailureFor(provider) {
		return qwenQuotaHold{}, false
	}
	window := ""
	if qwenPlanProvider(provider) {
		window = payload.quotaWindow()
	}
	hold := qwenQuotaHold{monthly: window == "month"}
	until := time.Unix(payload.Error.Quota.ResetAt, 0)
	if payload.Error.Quota.ResetAt <= 0 || (hold.monthly && !until.After(now)) {
		if hold.monthly {
			if until := modelStudioMonthlyRetryAfter(header, now); !until.IsZero() {
				hold.until, hold.authoritative = until, true
				return hold, true
			}
		}
		until, ok := modelStudioQuotaExpiry(window, now)
		hold.until = until
		return hold, ok
	}
	if until.Before(now.Add(time.Minute)) {
		until = now.Add(time.Minute)
	}
	maximum := now.Add(8 * 24 * time.Hour)
	if hold.monthly {
		maximum = now.Add(modelStudioMonthlyQuotaMax)
	}
	if until.After(maximum) {
		until = maximum
	}
	hold.until, hold.authoritative = until, true
	return hold, true
}

func qwenQuotaFailureJSON(provider accounts.Provider, body []byte) bool {
	var payload qwenErrorEnvelope
	return json.Unmarshal(qwenErrorJSON(body), &payload) == nil && payload.quotaFailureFor(provider)
}
