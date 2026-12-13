package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

type v2CostReportRow struct {
	Provider              string         `json:"provider"`
	Pool                  string         `json:"pool"`
	Model                 string         `json:"model"`
	Source                string         `json:"source"`
	Unit                  string         `json:"unit"`
	Kind                  string         `json:"kind"`
	Amount                *float64       `json:"amount"`
	Requests              int            `json:"requests"`
	InputTokens           int64          `json:"input_tokens"`
	CachedInputTokens     int64          `json:"cached_input_tokens"`
	CacheWriteInputTokens int64          `json:"cache_write_input_tokens"`
	OutputTokens          int64          `json:"output_tokens"`
	Throttled             int            `json:"throttled"`
	LastThrottleAt        *time.Time     `json:"last_throttle_at"`
	ByReason              map[string]int `json:"by_reason"`
}

type v2CostRecord struct {
	timestamp, model, alias, reason   string
	status                            int
	cost                              float64
	input, cached, cacheWrite, output int
}

func (s Server) v2CostReport(w http.ResponseWriter, r *http.Request, from, to time.Time) {
	query := r.URL.Query()
	account, model, pool := query.Get("account_id"), query.Get("model"), query.Get("pool")
	coverage := make([]v2ReportCoverage, 0, 2)
	rows := make([]v2CostReportRow, 0)
	read := func(provider, path string, scan func(func(v2CostRecord) bool) (bool, int, error)) error {
		if pool != "" && pool != provider {
			return nil
		}
		source := v2ReportCoverage{
			Provider: provider, Source: "price_schedule", Unit: "usd", Resolution: "request",
			OmittedDimensions: []string{"account_id"},
		}
		defer func() { coverage = append(coverage, source) }()
		if path == "" {
			return nil
		}
		byModelAndKind := map[[2]string]v2CostReportRow{}
		available, unreadable, err := scan(func(entry v2CostRecord) bool {
			at, err := time.Parse(time.RFC3339Nano, entry.timestamp)
			if err != nil {
				return false
			}
			if at.Before(from) || !at.Before(to) || account != "" {
				return true
			}
			if model != "" && model != entry.model && model != entry.alias {
				return true
			}
			kind := "estimated"
			if entry.cost <= 0 {
				kind = "unknown"
			}
			key := [2]string{entry.model, kind}
			row, found := byModelAndKind[key]
			if !found {
				row = v2CostReportRow{
					Provider: provider, Pool: provider, Model: entry.model, Kind: kind, Source: source.Source,
					Unit: source.Unit, ByReason: map[string]int{},
				}
			}
			if kind == "estimated" {
				total := entry.cost
				if row.Amount != nil {
					total += *row.Amount
				}
				row.Amount = &total
			}
			row.Requests++
			row.InputTokens += int64(entry.input)
			row.CachedInputTokens += int64(entry.cached)
			row.CacheWriteInputTokens += int64(entry.cacheWrite)
			row.OutputTokens += int64(entry.output)
			if entry.status == http.StatusTooManyRequests {
				row.Throttled++
				if row.LastThrottleAt == nil || at.After(*row.LastThrottleAt) {
					row.LastThrottleAt = piTimestamp(at)
				}
			}
			if reason := tokenUsageReasonLabel(entry.reason); reason != "" {
				row.ByReason[reason]++
			}
			byModelAndKind[key] = row
			return true
		})
		source.Available = available
		source.UnreadableRecords = unreadable
		for _, row := range byModelAndKind {
			rows = append(rows, row)
		}
		return err
	}
	var bedrockPath, azurePath string
	if s.Bedrock != nil {
		bedrockPath = s.Bedrock.CostLogPath
	}
	if s.AzureCodex != nil {
		azurePath = s.AzureCodex.CostLogPath
	}
	err := read("bedrock", bedrockPath, func(consume func(v2CostRecord) bool) (bool, int, error) {
		return v2ScanCost(r.Context(), bedrockPath, func(record bedrockCostRecord) bool {
			return consume(v2CostRecord{
				timestamp: record.Timestamp, model: record.Model, alias: bedrockModelShortName(record.Model),
				status: record.Status, cost: record.CostUSD, input: record.Usage.InputTokens, output: record.Usage.OutputTokens,
				cached: record.Usage.CacheReadTokens, cacheWrite: record.Usage.CacheWriteTokens,
			})
		})
	})
	if err == nil {
		err = read("azure-codex", azurePath, func(consume func(v2CostRecord) bool) (bool, int, error) {
			return v2ScanCost(r.Context(), azurePath, func(record azureCodexCostRecord) bool {
				return consume(v2CostRecord{
					timestamp: record.Timestamp, model: record.Model, alias: record.Deployment, reason: record.Reason,
					status: record.Status, cost: record.CostUSD, input: record.Usage.InputTokens, output: record.Usage.OutputTokens,
					cached: record.Usage.CachedTokens, cacheWrite: record.Usage.CacheWriteTokens,
				})
			})
		})
	}
	if err != nil {
		piError(w, "", http.StatusInternalServerError, "report_unavailable", "Usage cost could not be read")
		return
	}
	slices.SortFunc(rows, func(a, b v2CostReportRow) int {
		if byProvider := strings.Compare(a.Provider, b.Provider); byProvider != 0 {
			return byProvider
		}
		if byModel := strings.Compare(a.Model, b.Model); byModel != 0 {
			return byModel
		}
		return strings.Compare(a.Kind, b.Kind)
	})
	v2Page(w, r, rows, v2ReportMetadata(from, to, coverage...))
}

func v2ScanCost[T any](ctx context.Context, path string, consume func(T) bool) (available bool, unreadable int, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, 0, err
	}
	if !info.Mode().IsRegular() {
		return false, 0, errors.New("usage cost log must be a regular file")
	}
	scanner := bufio.NewScanner(io.LimitReader(f, info.Size()))
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return false, unreadable, err
		}
		if len(scanner.Bytes()) == 0 {
			continue
		}
		var entry T
		if json.Unmarshal(scanner.Bytes(), &entry) != nil || !consume(entry) {
			unreadable++
		}
	}
	return true, unreadable, scanner.Err()
}
