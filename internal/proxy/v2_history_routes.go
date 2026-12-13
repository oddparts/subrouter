package proxy

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

func (s Server) v2Accounts(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	azure, err := s.v2AzureAccounts()
	if err != nil {
		piError(w, "", 503, "accounts_unavailable", "Cannot read Azure accounts")
		return
	}
	for _, account := range azure {
		if id == account.ID {
			if strings.HasSuffix(r.URL.Path, "/usage") {
				writeJSON(w, account)
			} else {
				writeJSON(w, account.piAccountInfo)
			}
			return
		}
	}
	var items []accounts.AccountWithPolicy
	if id == "" {
		items, _, err = s.accountPolicySnapshotContext(r.Context())
	} else {
		var account accounts.AccountWithPolicy
		account, err = s.v2Account(r, id)
		if errors.Is(err, errAccountPolicyNotFound) {
			piError(w, "", http.StatusNotFound, "account_not_found", "Account not found")
			return
		}
		items = []accounts.AccountWithPolicy{account}
	}
	if err != nil {
		piError(w, "", http.StatusServiceUnavailable, "api_error", "Cannot read account policy")
		return
	}
	models, _ := s.piCachedCatalog(r)
	now := time.Now().UTC()
	usage, err := s.piUsage(items, models, now)
	if err != nil {
		piError(w, "", http.StatusServiceUnavailable, "api_error", "Cannot read accounts")
		return
	}
	if id == "" {
		usage = append(usage, azure...)
		inventory := make([]piAccountInfo, 0, len(usage))
		for _, account := range usage {
			inventory = append(inventory, account.piAccountInfo)
		}
		writeJSON(w, map[string]any{"accounts": inventory})
		return
	}
	account := usage[0]
	if !strings.HasSuffix(r.URL.Path, "/usage") {
		writeJSON(w, account.piAccountInfo)
		return
	}
	from, to, err := v2Range(r)
	if err != nil {
		piError(w, "", http.StatusBadRequest, "invalid_range", "Use a time range of at most 30 days")
		return
	}
	a := items[0].Account
	doc := v2HistoryDocument{}
	if s.AccountRef != nil {
		doc, err = v2HistoryFor(s.AccountRef.store, a).read(a)
		if err != nil {
			piError(w, "", http.StatusServiceUnavailable, "api_error", "Cannot read account usage history")
			return
		}
	}
	account.Windows = doc.windowsInRange(account, models, a, now, from, to)
	writeJSON(w, account)
}

func (doc v2HistoryDocument) windowsInRange(account piAccount, models []piModel, a accounts.Account, now, from, to time.Time) []piWindow {
	windows := account.Windows
	for i := range windows {
		series, exists := doc.Windows[windows[i].ID]
		if exists && series.Window.ObservedAt != nil && (windows[i].ObservedAt == nil || series.Window.ObservedAt.After(*windows[i].ObservedAt)) {
			windows[i] = series.Window
			windows[i].feature = series.Feature
			windows[i].setModels(models, accountProviderOrCodex(a), account.key)
		}
		windows[i].setHistoricalReadings(series.Readings, now, from, to)
		delete(doc.Windows, windows[i].ID)
	}
	for _, series := range doc.Windows {
		w := series.Window
		w.setHistoricalReadings(series.Readings, now, from, to)
		if len(w.Readings) != 0 {
			w.feature = series.Feature
			w.setModels(models, accountProviderOrCodex(a), account.key)
			windows = append(windows, w)
		}
	}
	slices.SortFunc(windows, func(a, b piWindow) int { return strings.Compare(a.ID, b.ID) })
	return windows
}

func (w *piWindow) setHistoricalReadings(samples []v2HistoryReading, now, from, to time.Time) {
	for _, recent := range w.Readings {
		reading := piReading{At: recent.At, Unit: w.Unit, Used: recent.Used, ResetAt: recent.ResetAt}
		if w.Unit == "percentage_point" {
			reading.UsedPercent = recent.Used
		}
		samples = append(samples, v2HistoryReading{piReading: reading})
	}
	w.Readings = []piWindowReading{}
	for _, sample := range compactV2History(samples, now) {
		if !sample.At.Before(from) && sample.At.Before(to) {
			reading := sample.windowReading(w.Unit)
			reading.Discontinuous = sample.Discontinuous
			w.Readings = append(w.Readings, reading)
		}
	}
}
