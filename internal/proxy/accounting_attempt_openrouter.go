package proxy

import (
	"net/url"
	"strconv"
	"strings"
)

func officialOpenRouterUsageURL(u *url.URL) bool {
	if u == nil || u.Scheme != "https" || u.User != nil || !strings.EqualFold(u.Hostname(), "openrouter.ai") ||
		u.Port() != "" && u.Port() != "443" {
		return false
	}
	switch u.EscapedPath() {
	case "/api/v1/chat/completions", "/api/v1/responses":
		return true
	}
	return false
}

type reportedUsageCost string

func (c *reportedUsageCost) UnmarshalJSON(raw []byte) error {
	*c = ""
	if len(raw) > 0 && len(raw) <= 128 && raw[0] >= '0' && raw[0] <= '9' {
		*c = reportedUsageCost(raw)
	}
	return nil
}

func (e *accountingUsageEvidence) observeOpenRouterCost(event *tokenUsageEvent) {
	wire := event.Usage
	switch event.Type {
	case "response.completed", "response.incomplete":
		if event.Response == nil {
			return
		}
		wire = event.Response.Usage
	case "", "error":
	default:
		return
	}
	if wire != nil {
		if amount := exactUsageCost(wire.ReportedCost); amount != "" {
			e.openRouterCredits = amount
		}
	}
}

func exactUsageCost(value reportedUsageCost) string {
	decimal := string(value)
	i := strings.IndexAny(decimal, "eE")
	if i < 0 {
		return decimal
	}
	exponent, err := strconv.Atoi(decimal[i+1:])
	if err != nil || exponent < -1000 || exponent > 1000 {
		return ""
	}
	whole, fraction, _ := strings.Cut(decimal[:i], ".")
	digits := whole + fraction
	significant := strings.TrimLeft(digits, "0")
	if significant == "" {
		return "0"
	}
	point := len(whole) + exponent - (len(digits) - len(significant))
	switch {
	case point <= 0:
		return "0." + strings.Repeat("0", -point) + significant
	case point >= len(significant):
		return significant + strings.Repeat("0", point-len(significant))
	default:
		return significant[:point] + "." + significant[point:]
	}
}
