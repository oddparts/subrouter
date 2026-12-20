package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"oddparts.dev/subrouter/internal/accounts"
)

const (
	modelMetadataBase     = "https://models.dev/experimental/v2.0/providers/"
	codexMetadataSource   = "https://raw.githubusercontent.com/openai/codex/main/codex-rs/models-manager/models.json"
	modelMetadataInterval = 6 * time.Hour
	modelMetadataMaxAge   = 48 * time.Hour
	modelMetadataRetry    = 5 * time.Minute
)

type piModelProfile struct {
	Summary    string `json:"summary"`
	Source     string `json:"source"`
	VerifiedAt string `json:"verified_at"`
}

type piPriceBand struct {
	Min *int `json:"min_inclusive,omitempty"`
	Max *int `json:"max_inclusive,omitempty"`
}

type piModelEffort struct {
	DefaultLevel string          `json:"default_level,omitempty"`
	Levels       []piEffortLevel `json:"levels,omitempty"`
	Source       string          `json:"source"`
	VerifiedAt   string          `json:"verified_at"`
}

type piEffortLevel struct {
	ID          string `json:"id"`
	Description string `json:"description"`
}

type piModelPrice struct {
	Kind             string       `json:"kind"`
	Unit             string       `json:"unit"`
	InputPerMillion  float64      `json:"input_per_million"`
	OutputPerMillion float64      `json:"output_per_million"`
	InputTokens      *piPriceBand `json:"input_tokens,omitempty"`
	Pool             string       `json:"pool"`
	Source           string       `json:"source"`
	VerifiedAt       string       `json:"verified_at"`
	Applicability    string       `json:"applicability,omitempty"`
}

type metadataRoute struct{ pool, profile, tariff string }

func piMetadataRoute(provider accounts.Provider, auth accounts.AuthMode) metadataRoute {
	switch provider {
	case "", accounts.ProviderCodex:
		if auth == accounts.AuthModeAPIKey {
			return metadataRoute{"openai", "openai", "openai"}
		}
		return metadataRoute{"codex", "openai-codex", "openai"}
	case accounts.ProviderClaude:
		return metadataRoute{"claude", "anthropic", "anthropic"}
	case accounts.ProviderKimi:
		return metadataRoute{"kimi", "kimi-code-plan-cn", "moonshotai"}
	case accounts.ProviderQwenToken, accounts.ProviderQwenAnthropic:
		return metadataRoute{"qwen-token", "alibaba-token-plan", "alibaba"}
	default:
		return metadataRoute{}
	}
}

type feedRate struct {
	Price     *float64 `json:"price"`
	Overrides []struct {
		Price *float64                   `json:"price"`
		When  map[string]json.RawMessage `json:"when"`
	} `json:"overrides"`
}

type feedModel struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	DisplayName  string `json:"display_name"`
	Description  string `json:"description"`
	CanonicalID  string `json:"canonical_id"`
	Released     string `json:"release_date"`
	Slug         string `json:"slug"`
	DefaultLevel string `json:"default_reasoning_level"`
	Efforts      []struct {
		Effort      string `json:"effort"`
		Description string `json:"description"`
	} `json:"supported_reasoning_levels"`
	Cost struct {
		Text struct{ Input, Output feedRate }
	} `json:"cost"`
	Limit struct {
		Context int `json:"context"`
		Output  int `json:"output"`
	} `json:"limit"`
	verifiedAt string
}

type metadataShard struct {
	models        map[string]feedModel
	etag          string
	checked, next time.Time
}

// ModelMetadata holds public data only. The shared worker never uses account credentials.
type ModelMetadata struct {
	mu     sync.Mutex
	shards map[string]metadataShard
	wake   chan struct{}
	base   string
	client *http.Client
}

func NewModelMetadata() *ModelMetadata {
	return &ModelMetadata{
		shards: make(map[string]metadataShard), wake: make(chan struct{}, 1), base: modelMetadataBase,
		client: &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (m *ModelMetadata) observe(route metadataRoute) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, shard := range []string{route.profile, route.tariff} {
		if shard == "" {
			continue
		}
		if _, seen := m.shards[shard]; seen {
			continue
		}
		m.shards[shard] = metadataShard{}
		select {
		case m.wake <- struct{}{}:
		default:
		}
	}
}

func (s Server) RunModelMetadata(ctx context.Context) {
	if s.ModelMetadata == nil {
		return
	}
	observe := func(items []accounts.Account) {
		for _, a := range items {
			s.ModelMetadata.observe(piMetadataRoute(a.Provider, a.AuthMode))
		}
	}
	observe(s.Accounts)
	if s.AccountRef != nil {
		items, _ := s.AccountRef.Snapshot()
		observe(items)
	}
	s.ModelMetadata.run(ctx)
}

func (m *ModelMetadata) run(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		m.refresh(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		case <-tick.C:
		}
	}
}

func (m *ModelMetadata) refresh(ctx context.Context, now time.Time) {
	m.mu.Lock()
	due := make(map[string]metadataShard)
	for name, shard := range m.shards {
		if !now.Before(shard.next) {
			due[name] = shard
		}
	}
	m.mu.Unlock()
	for name, old := range due {
		if ctx.Err() != nil {
			return
		}
		next := m.fetch(ctx, name, old, now)
		m.mu.Lock()
		m.shards[name] = next
		m.mu.Unlock()
	}
}

func metadataSource(name string) string {
	if name == "openai-codex" {
		return codexMetadataSource
	}
	return modelMetadataBase + name + ".json"
}

func (m *ModelMetadata) fetch(ctx context.Context, name string, old metadataShard, now time.Time) metadataShard {
	old.next = now.Add(modelMetadataRetry)
	source := metadataSource(name)
	if m.base != modelMetadataBase {
		source = m.base + name + ".json"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return old
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Subrouter-Model-Catalog/1.0")
	if old.etag != "" {
		req.Header.Set("If-None-Match", old.etag)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return old
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified && old.models != nil {
		old.checked, old.next = now, now.Add(modelMetadataInterval)
		return old
	}
	if resp.StatusCode != http.StatusOK {
		return old
	}
	const maxBytes = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || len(body) > maxBytes {
		return old
	}
	models := parseModelFeed(name, body)
	if models == nil {
		return old
	}
	for id, row := range models {
		previous := old.models[id]
		row.verifiedAt = previous.verifiedAt
		if row.verifiedAt == "" || !reflect.DeepEqual(previous, row) {
			row.verifiedAt = now.UTC().Format(time.DateOnly)
		}
		models[id] = row
	}
	return metadataShard{models: models, etag: resp.Header.Get("ETag"), checked: now, next: now.Add(modelMetadataInterval)}
}

func parseModelFeed(name string, body []byte) map[string]feedModel {
	if name == "openai-codex" {
		var doc struct{ Models []feedModel }
		if json.Unmarshal(body, &doc) != nil || doc.Models == nil {
			return nil
		}
		models := make(map[string]feedModel, len(doc.Models))
		for _, row := range doc.Models {
			if _, exists := models[row.Slug]; row.Slug == "" || exists {
				return nil
			}
			row.ID = row.Slug
			models[row.ID] = row
		}
		return models
	}
	var doc struct {
		ID     string
		Models map[string]feedModel
	}
	if json.Unmarshal(body, &doc) != nil || doc.ID != name {
		return nil
	}
	return doc.Models
}

func (m *ModelMetadata) snapshot(now time.Time) map[string]metadataShard {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make(map[string]metadataShard, len(m.shards))
	for name, shard := range m.shards {
		if now.Sub(shard.checked) < modelMetadataMaxAge {
			result[name] = shard
		}
	}
	return result
}

func (m *piModel) applyPublishedMetadata(shards map[string]metadataShard) {
	bindings := make([]piBinding, 0, len(m.allowed))
	for _, b := range m.allowed {
		bindings = append(bindings, b)
	}
	slices.SortFunc(bindings, func(a, b piBinding) int {
		if n := strings.Compare(string(a.provider), string(b.provider)); n != 0 {
			return n
		}
		if n := strings.Compare(string(a.auth), string(b.auth)); n != 0 {
			return n
		}
		return strings.Compare(a.model, b.model)
	})
	priceIDs := map[metadataRoute]string{}
	for _, b := range bindings {
		route := piMetadataRoute(b.provider, b.auth)
		if id, seen := priceIDs[route]; !seen || id == b.model {
			priceIDs[route] = b.model
		} else {
			priceIDs[route] = ""
		}
	}
	singleRoute := len(priceIDs) == 1
	for _, b := range bindings {
		route := piMetadataRoute(b.provider, b.auth)
		profile := shards[route.profile]
		if row := profile.models[b.model]; row.ID == b.model {
			// Token Plan's /models omits context_window; fill it from the sourced profile unless the provider gave one.
			if m.Context <= 0 && row.Limit.Context > 0 {
				m.Context = row.Limit.Context
			}
			if m.nameFallback {
				name := cleanMetadataText(row.DisplayName)
				if name == "" {
					name = cleanMetadataText(row.Name)
				}
				if name != "" {
					m.Name, m.nameFallback = name, false
				}
			}
			if text := cleanMetadataText(row.Description); m.Profile == nil && text != "" {
				m.Profile = &piModelProfile{Summary: text, Source: metadataSource(route.profile), VerifiedAt: row.verifiedAt}
			}
			if route.pool == "codex" && singleRoute && priceIDs[route] == b.model {
				m.Effort = piCodexFeedEffort(row, m.Thinking)
			}
		}
		if priceIDs[route] != b.model {
			continue
		}
		delete(priceIDs, route)
		if row := piReferenceModel(shards, route, b.model); row.ID != "" {
			m.Pricing = append(m.Pricing, piFeedPrices(row, route, row.verifiedAt)...)
		}
	}
}

func piReferenceModel(shards map[string]metadataShard, route metadataRoute, wire string) feedModel {
	tariff := shards[route.tariff].models
	if route.profile == route.tariff || route.pool == "codex" {
		if row := tariff[wire]; row.ID == wire {
			return row
		}
		return feedModel{}
	}
	profile := shards[route.profile].models[wire]
	_, id, _ := strings.Cut(profile.CanonicalID, "/")
	if row := tariff[id]; id != "" && row.ID == id && row.CanonicalID == profile.CanonicalID &&
		profile.ID == wire && profile.Released != "" && row.Released == profile.Released {
		return row
	}
	return feedModel{}
}

func cleanMetadataText(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 512 || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return ""
	}
	return value
}

func piCodexEffortSupported(id string) bool {
	switch id {
	case "off", "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return true
	default:
		return false
	}
}

func piCodexFeedEffort(row feedModel, supported []string) *piModelEffort {
	canShow := func(id string) bool { return slices.Contains(supported, id) && piCodexEffortSupported(id) }
	e := &piModelEffort{Source: codexMetadataSource, VerifiedAt: row.verifiedAt}
	if canShow(row.DefaultLevel) {
		e.DefaultLevel = row.DefaultLevel
	}
	for _, level := range row.Efforts {
		if text := cleanMetadataText(level.Description); canShow(level.Effort) && text != "" {
			e.Levels = append(e.Levels, piEffortLevel{ID: level.Effort, Description: text})
		}
	}
	if e.DefaultLevel == "" && len(e.Levels) == 0 {
		return nil
	}
	return e
}

func piFeedPrices(row feedModel, route metadataRoute, date string) []piModelPrice {
	in, out := row.Cost.Text.Input, row.Cost.Text.Output
	// A secondary feed's zero cannot establish a free tariff.
	if in.Price == nil || out.Price == nil || *in.Price <= 0 || *out.Price <= 0 {
		return nil
	}
	price := piModelPrice{
		Kind: "api_reference", Unit: "USD", Pool: route.pool,
		InputPerMillion: *in.Price, OutputPerMillion: *out.Price,
		Source: modelMetadataBase + route.tariff + ".json", VerifiedAt: date,
		Applicability: "Standard uncached text; excludes region, speed and batch adjustments.",
	}
	if len(in.Overrides) == 0 && len(out.Overrides) == 0 {
		return []piModelPrice{price}
	}
	if len(in.Overrides) != 1 || len(out.Overrides) != 1 {
		return nil
	}
	i, o := in.Overrides[0], out.Overrides[0]
	if i.Price == nil || o.Price == nil || *i.Price <= 0 || *o.Price <= 0 {
		return nil
	}
	threshold := func(when map[string]json.RawMessage) int {
		var bounds map[string]int
		if len(when) != 1 || json.Unmarshal(when["context"], &bounds) != nil || len(bounds) != 1 {
			return 0
		}
		return bounds["gt"]
	}
	maxInput := threshold(i.When)
	if maxInput <= 0 || maxInput > 100_000_000 || maxInput != threshold(o.When) {
		return nil
	}
	long := price
	price.InputTokens = &piPriceBand{Max: &maxInput}
	minInput := maxInput + 1
	long.InputTokens = &piPriceBand{Min: &minInput}
	long.InputPerMillion, long.OutputPerMillion = *i.Price, *o.Price
	return []piModelPrice{price, long}
}
