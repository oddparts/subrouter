package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mattn/go-runewidth"
	"oddparts.dev/subrouter/internal/accounts"
)

func TestUsageGridClaudeExtraCellMergesStateAndDollars(t *testing.T) {
	limit := 5000.0
	used := 2204.0
	spent := 5000.0
	balance := 374.0
	zero := 0.0

	for _, tc := range []struct {
		name  string
		extra *accounts.ExtraUsageInfo
		text  string
		style string
	}{
		{
			name:  "balance over cap",
			extra: &accounts.ExtraUsageInfo{IsEnabled: true, MonthlyLimit: &limit, UsedCredits: &used, CreditsBalance: &balance},
			text:  "$3.74/$50.00", style: ansiGreen,
		},
		{
			name:  "empty balance",
			extra: &accounts.ExtraUsageInfo{IsEnabled: true, MonthlyLimit: &limit, CreditsBalance: &zero},
			text:  "$0.00/$50.00", style: ansiYellow,
		},
		{
			name:  "balance without cap",
			extra: &accounts.ExtraUsageInfo{IsEnabled: true, UsedCredits: &used, CreditsBalance: &balance},
			text:  "$3.74", style: ansiGreen,
		},
		{
			name:  "metered spend",
			extra: &accounts.ExtraUsageInfo{IsEnabled: true, MonthlyLimit: &limit, UsedCredits: &used},
			text:  "$22.04/$50.00", style: ansiGreen,
		},
		{
			name:  "metered spend at cap",
			extra: &accounts.ExtraUsageInfo{IsEnabled: true, MonthlyLimit: &limit, UsedCredits: &spent},
			text:  "$50.00/$50.00", style: ansiYellow,
		},
		{
			name:  "enabled with nothing known",
			extra: &accounts.ExtraUsageInfo{IsEnabled: true, MonthlyLimit: &limit},
			text:  "on", style: ansiGreen,
		},
		{
			name:  "off",
			extra: &accounts.ExtraUsageInfo{IsEnabled: false, MonthlyLimit: &limit, CreditsBalance: &balance},
			text:  "off", style: ansiDim,
		},
		{
			name:  "off with reason",
			extra: &accounts.ExtraUsageInfo{IsEnabled: false, DisabledReason: "out_of_credits", CreditsBalance: &zero},
			text:  "off · out of credits", style: ansiDim,
		},
		{
			name:  "balance with unknown enablement",
			extra: &accounts.ExtraUsageInfo{EnablementUnknown: true, CreditsBalance: &zero},
			text:  "$0.00", style: ansiYellow,
		},
		{
			name:  "metered spend with unknown enablement",
			extra: &accounts.ExtraUsageInfo{EnablementUnknown: true, MonthlyLimit: &limit, UsedCredits: &used},
			text:  "$22.04/$50.00", style: ansiGreen,
		},
		{
			name:  "nothing known",
			extra: &accounts.ExtraUsageInfo{EnablementUnknown: true},
			text:  "?", style: ansiYellow,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cell := usageGridClaudeExtraCell(srUsageRow{extraUsage: tc.extra})
			if cell.Text != tc.text || cell.Style != tc.style {
				t.Fatalf("cell = %+v, want %q styled %q", cell, tc.text, tc.style)
			}
		})
	}
}

func TestClaudeStatusTableHasOneExtraUsageColumn(t *testing.T) {
	t.Setenv("COLUMNS", "220")
	balance := 98.0
	rows := []srUsageRow{
		{
			email: "a@example.com", provider: accounts.ProviderClaude, authMode: accounts.AuthModeOAuth, planType: "max",
			extraUsage: &accounts.ExtraUsageInfo{EnablementUnknown: true, CreditsBalance: &balance},
		},
		{
			email: "b@example.com", provider: accounts.ProviderClaude, authMode: accounts.AuthModeOAuth, planType: "max",
			extraUsage: &accounts.ExtraUsageInfo{IsEnabled: false, DisabledReason: "spend_limit_reached"},
		},
	}
	columns := usageGridColumnsForRows(&bytes.Buffer{}, false, rows)
	var extra *usageGridColumn
	for i := range columns {
		if columns[i].Title == "$" {
			t.Fatalf("Claude table still has a separate $ column: %+v", columns)
		}
		if columns[i].Key == "Extra" {
			extra = &columns[i]
		}
	}
	if extra == nil {
		t.Fatalf("no Extra usage column: %+v", columns)
	}
	if want := runewidth.StringWidth("off · spend limit reached"); extra.Width < want {
		t.Fatalf("Extra usage width = %d, want at least %d", extra.Width, want)
	}

	var out bytes.Buffer
	displayUsageRows(&out, rows, false)
	for _, want := range []string{"Extra usage", "$0.98", "off · spend limit reached"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("status output missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "?") {
		t.Fatalf("status output shows an unknown marker beside a known balance:\n%s", out.String())
	}
}
