package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

const (
	srV2Accounts = "/accounts"
	srV2Usage    = "/usage"
	srV2Sessions = "/sessions"
)

type srV2Account struct {
	PrepaidBalanceCents *float64          `json:"prepaid_balance_cents"`
	ID                  string            `json:"id"`
	Pool                accounts.Provider `json:"pool"`
	AuthMode            accounts.AuthMode `json:"auth_mode"`
	Plan                string            `json:"plan"`
	State               string            `json:"state"`
	Models              []string          `json:"models"`
	Windows             []srV2Window      `json:"windows"`

	Subscription            *accounts.SubscriptionInfo `json:"subscription"`
	SubscriptionObservation *accounts.ObservationMeta  `json:"subscription_observation"`
}

type srV2Window struct {
	ID         string    `json:"id"`
	Seconds    int64     `json:"seconds"`
	Models     []string  `json:"models"`
	Unit       string    `json:"unit"`
	Used       *float64  `json:"used"`
	Remaining  *float64  `json:"remaining"`
	Limit      *float64  `json:"limit"`
	ObservedAt time.Time `json:"observed_at"`
	ResetAt    time.Time `json:"reset_at"`
}

func (a srV2Account) usageStatus(asOf time.Time) remoteServerUsageStatus {
	enabled := a.State != "disabled_by_user"
	status := remoteServerUsageStatus{
		ID: a.ID, Provider: a.Pool, AuthMode: a.AuthMode, PlanType: a.Plan, Enabled: &enabled,
	}
	status.Subscription = a.Subscription
	status.SubscriptionObservation = a.SubscriptionObservation
	if a.Models != nil {
		count := len(a.Models)
		status.ProviderModels = &count
	}
	switch a.State {
	case "disabled_by_provider":
		status.Error = "disabled by provider"
	case "login_required":
		status.Error = "login required"
	}
	for _, w := range a.Windows {
		if status.UsageFetchedAt.IsZero() || (!w.ObservedAt.IsZero() && w.ObservedAt.Before(status.UsageFetchedAt)) {
			status.UsageFetchedAt = w.ObservedAt
		}
		if a.Pool == accounts.ProviderClaude && w.Unit == "usd_cent" {
			status.ExtraUsage = &accounts.ExtraUsageInfo{
				EnablementUnknown: true, UsedCredits: w.Used, MonthlyLimit: w.Limit,
			}
			continue
		}
		if w.ID == "credits" && w.Remaining != nil {
			status.Credits = &accounts.CreditsInfo{
				HasCredits: *w.Remaining > 0, Balance: strconv.FormatFloat(*w.Remaining, 'f', -1, 64),
				Unit: w.Unit, Total: w.Limit,
			}
			continue
		}
		window, known := w.usageWindow()
		if known {
			status.Windows = append(status.Windows, window)
			status.QuotaUsageKnown = true
		}
	}
	if a.Pool == accounts.ProviderClaude && a.PrepaidBalanceCents != nil {
		if status.ExtraUsage == nil {
			status.ExtraUsage = &accounts.ExtraUsageInfo{EnablementUnknown: true}
		}
		status.ExtraUsage.CreditsBalance = a.PrepaidBalanceCents
	}
	observation := accounts.ObservationUnknown
	if !status.UsageFetchedAt.IsZero() {
		observation = accounts.ObservationFresh
		if asOf.Sub(status.UsageFetchedAt) >= 2*time.Minute {
			observation = accounts.ObservationStale
		}
	}
	status.UsageObservation = &accounts.ObservationMeta{State: observation, ObservedAt: status.UsageFetchedAt}
	return status
}

func (w srV2Window) usageWindow() (accounts.UsageWindow, bool) {
	if w.Used == nil || (w.Unit != "percentage_point" && w.Unit != "provider_quantity") {
		return accounts.UsageWindow{}, false
	}
	usedPercent := *w.Used
	if w.Unit == "provider_quantity" {
		if w.Limit == nil || *w.Limit <= 0 {
			return accounts.UsageWindow{}, false
		}
		usedPercent = 100 * *w.Used / *w.Limit
	}
	name := w.ID
	if _, suffix, ok := strings.Cut(w.ID, "/"); ok && len(w.Models) > 0 {
		name = suffix
	}
	if unescaped, err := url.PathUnescape(name); err == nil {
		name = unescaped
	}
	window := accounts.UsageWindow{
		Name: name, UsedPercent: usedPercent, LimitWindowSeconds: w.Seconds, ResetAt: w.ResetAt,
	}
	if w.Unit == "provider_quantity" {
		window.Used, window.Remaining, window.Limit = w.Used, w.Remaining, w.Limit
	}
	if len(w.Models) > 0 {
		window.Feature = strings.Join(w.Models, ", ")
	}
	return window, true
}

func (r srRunner) serverV2StatusClient(ctx context.Context, server srServerConfig, timeout time.Duration) (*srV2Client, error) {
	// Manager views still carry labels and operator fields on the legacy API.
	if server.requestClient != nil || strings.TrimSpace(server.AdminToken) != "" {
		return nil, nil
	}
	client, err := r.serverV2Client(ctx, server, timeout)
	if err != nil || client.supports(http.MethodGet, srV2Sessions) {
		return nil, err
	}
	return client, nil
}

func (r srRunner) fetchServerStatusUsage(ctx context.Context, server srServerConfig) ([]remoteServerUsageStatus, bool, error) {
	if !srObservationRefresh(ctx) {
		client, err := r.serverV2StatusClient(ctx, server, 15*time.Second)
		if err != nil {
			return nil, false, err
		}
		if client.supports(http.MethodGet, srV2Usage) {
			statuses, err := client.fetchUsage(ctx)
			return statuses, true, err
		}
	}
	return r.fetchServerUsageStatuses(ctx, server)
}

func (c *srV2Client) fetchUsage(ctx context.Context) ([]remoteServerUsageStatus, error) {
	var snapshot struct {
		AsOf     time.Time     `json:"as_of"`
		Accounts []srV2Account `json:"accounts"`
	}
	if err := c.do(ctx, http.MethodGet, srV2Usage+"?snapshot=1", nil, &snapshot); err != nil {
		return nil, err
	}
	if snapshot.Accounts == nil || snapshot.AsOf.IsZero() {
		return nil, fmt.Errorf("server API v2 returned invalid usage")
	}
	statuses := make([]remoteServerUsageStatus, 0, len(snapshot.Accounts))
	for _, account := range snapshot.Accounts {
		statuses = append(statuses, account.usageStatus(snapshot.AsOf))
	}
	return statuses, nil
}

func (c *srV2Client) fetchAccounts(ctx context.Context) ([]srV2Account, error) {
	var inventory struct {
		Accounts []srV2Account `json:"accounts"`
	}
	err := c.do(ctx, http.MethodGet, srV2Accounts, nil, &inventory)
	return inventory.Accounts, err
}

func (r srRunner) listV2Accounts(ctx context.Context, client *srV2Client, server srServerConfig) error {
	inventory, err := client.fetchAccounts(ctx)
	if err != nil {
		return err
	}
	if inventory == nil {
		return fmt.Errorf("server API v2 returned invalid account inventory")
	}
	fmt.Fprintln(r.out, r.serverHeading(server))
	inventory = slices.DeleteFunc(inventory, func(a srV2Account) bool { return !r.matchesProvider(a.Pool) })
	if len(inventory) == 0 {
		fmt.Fprintln(r.out, "No accounts configured on server.")
		return nil
	}
	fmt.Fprintln(r.out)
	for _, account := range inventory {
		pool := string(account.Pool)
		if account.Plan != "" {
			pool += "/" + account.Plan
		}
		fmt.Fprintf(r.out, "  %s  %s  %s\n", account.ID, pool, strings.ReplaceAll(account.State, "_", " "))
	}
	return nil
}
