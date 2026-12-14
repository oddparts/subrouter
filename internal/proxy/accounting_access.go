package proxy

import (
	"net/http"
	"strings"
)

func (s Server) accountingExportPool(r *http.Request) string {
	if !matchesConfiguredBearerToken(r, s.AccountingExportToken, "") {
		return ""
	}
	if s.AccountingExportPool != "" {
		return s.AccountingExportPool
	}
	return "default"
}

func (s Server) accountingPoolActive(pool string) bool {
	if pool == "default" {
		return true
	}
	id, ok := strings.CutPrefix(pool, "tenant/")
	if !ok || id == "" || s.AccountingTenants == nil {
		return false
	}
	list, err := s.AccountingTenants.List()
	if err != nil {
		return false
	}
	for _, t := range list {
		if t.ID == id {
			return !t.Retired
		}
	}
	return false
}

// Reject telemetry credentials before a permissive local listener can proxy them upstream.
func (s Server) restrictTelemetry(next http.Handler) http.Handler {
	if s.MetricsToken == "" && s.AccountingExportToken == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if matchesConfiguredBearerToken(r, s.MetricsToken, "") {
			if r.Method != "GET" || r.URL.Path != v2Base+"/diagnostics/metrics" {
				http.Error(w, "forbidden", 403)
				return
			}
		} else if s.accountingExportPool(r) != "" {
			if r.Method != "GET" || r.URL.Path != v2Base+"/usage/events" {
				http.Error(w, "forbidden", 403)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
