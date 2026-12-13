package main

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"time"
)

func (r srRunner) resetRemoteV2(ctx context.Context, v2 *srV2Client, server srServerConfig, id string, all, dryRun, listCandidates bool, minWait int64, confirm func(int) error) error {
	preview := listCandidates || confirm != nil
	payload, err := v2ResetRequest(ctx, v2, server, id, all || listCandidates, dryRun || preview, minWait)
	if err != nil {
		return err
	}
	if err := requireReportedWaits(server, minWait, payload.Results); err != nil {
		return err
	}
	if preview {
		printResetCandidates(r.out, time.Now(), payload.Results)
	}
	if listCandidates {
		return nil
	}
	if confirm == nil {
		if id == "" && !all && !dryRun && len(payload.Results) == 0 {
			return fmt.Errorf("no cooked account has a rate-limit reset credit available")
		}
		printResetResults(r.out, dryRun, payload.Reset, payload.Results)
		return resetFailuresError(payload.Results)
	}
	var targets []string
	seen := make(map[string]bool)
	for _, result := range payload.Results {
		if result.Eligible && result.Error == "" && result.WeeklyWaitSeconds >= minWait && !seen[result.Email] {
			seen[result.Email] = true
			targets = append(targets, result.Email)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	if err := confirm(len(targets)); err != nil {
		return err
	}
	var results []remoteResetResult
	var reset int
	for _, target := range targets {
		out, err := v2ResetRequest(ctx, v2, server, target, false, false, minWait)
		if err != nil {
			if len(results) != 0 {
				printResetResults(r.out, false, reset, results)
			}
			return err
		}
		reset += out.Reset
		results = append(results, out.Results...)
	}
	printResetResults(r.out, false, reset, results)
	return resetFailuresError(results)
}

func v2ResetRequest(ctx context.Context, v2 *srV2Client, server srServerConfig, id string, all, dryRun bool, minWait int64) (remoteResetPayload, error) {
	input := struct {
		DryRun  bool   `json:"dry_run"`
		ID      string `json:"account_id,omitempty"`
		Select  string `json:"selection,omitempty"`
		MinWait int64  `json:"min_wait_seconds,omitempty"`
	}{DryRun: dryRun, ID: id, MinWait: minWait}
	if all {
		input.Select = "all"
	} else if id == "" {
		input.Select = "best"
	}
	var response struct {
		OK      bool  `json:"ok"`
		Reset   int   `json:"reset"`
		DryRun  *bool `json:"dry_run"`
		Results []struct {
			ID string `json:"account_id"`
			remoteResetResult
		} `json:"results"`
	}
	if err := v2.doWithHeaders(ctx, http.MethodPost, srV2Base+"/admin/quota-resets", input, &response, srV2IdempotencyHeaders()); err != nil {
		return remoteResetPayload{}, redactServerRequestError(err, server)
	}
	if !response.OK || response.DryRun == nil || *response.DryRun != dryRun {
		return remoteResetPayload{}, fmt.Errorf("server %s returned an invalid quota-reset response", server.Name)
	}
	out := remoteResetPayload{Reset: response.Reset, DryRun: dryRun}
	for _, result := range response.Results {
		if !srV2AccountIDPattern.MatchString(result.ID) || id != "" && result.ID != id {
			return remoteResetPayload{}, fmt.Errorf("server %s returned an invalid quota-reset account ID", server.Name)
		}
		result.Email = result.ID
		result.Display = srV2AccountSelectorPrefix + result.ID
		out.Results = append(out.Results, result.remoteResetResult)
	}
	return out, nil
}

func (r srRunner) resetListRemoteV2(ctx context.Context, server srServerConfig) (bool, error) {
	v2, err := r.serverV2Client(ctx, server, 60*time.Second)
	if err != nil || v2 == nil || !v2.supports(http.MethodGet, "/admin/reset-credits") {
		return false, err
	}
	var response struct {
		OK       bool `json:"ok"`
		Accounts []struct {
			ID string `json:"account_id"`
			resetCreditsAccount
		} `json:"accounts"`
	}
	if err := v2.do(ctx, http.MethodGet, srV2Base+"/admin/reset-credits", nil, &response); err != nil {
		return true, redactServerRequestError(err, server)
	}
	if !response.OK {
		return true, fmt.Errorf("server %s returned an invalid reset-credits response", server.Name)
	}
	entries := make([]resetCreditsAccount, 0, len(response.Accounts))
	for _, account := range response.Accounts {
		if !srV2AccountIDPattern.MatchString(account.ID) {
			return true, fmt.Errorf("server %s returned an invalid reset-credit account ID", server.Name)
		}
		account.Email = srV2AccountSelectorPrefix + account.ID
		entries = append(entries, account.resetCreditsAccount)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Email < entries[j].Email })
	printResetCredits(r.out, time.Now(), entries)
	return true, nil
}
