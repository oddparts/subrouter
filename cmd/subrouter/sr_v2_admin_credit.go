package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"net/http"
	"time"

	"oddparts.dev/subrouter/internal/proxy"
)

func (r srRunner) setKeyCreditV2(ctx context.Context, server srServerConfig, flags *flag.FlagSet, id string, amount float64, expires string, spent float64) error {
	var amountSet, spentSet bool
	flags.Visit(func(f *flag.Flag) {
		amountSet = amountSet || f.Name == "amount"
		spentSet = spentSet || f.Name == "spent"
	})
	if !amountSet || expires == "" {
		return fmt.Errorf("setting a grant by opaque account ID requires both --amount and --expires")
	}
	if amount < 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
		return fmt.Errorf("--amount must be a finite, nonnegative value")
	}
	at, err := parseKeyCreditExpiry(expires)
	if err != nil {
		return err
	}
	body := map[string]any{"grant_usd": amount, "expires_at": at}
	if spentSet {
		if spent < 0 || math.IsNaN(spent) || math.IsInf(spent, 0) {
			return fmt.Errorf("--spent must be a finite, nonnegative value")
		}
		body["spent_usd"] = spent
	}
	return r.keyCreditV2(ctx, server, http.MethodPut, id, body)
}

func (r srRunner) keyCreditV2(ctx context.Context, server srServerConfig, method, id string, body any) error {
	v2, err := r.serverV2Client(ctx, server, 15*time.Second)
	if err != nil {
		return err
	}
	if v2 == nil || !v2.supports(method, "/admin/accounts/{id}/credit") {
		return fmt.Errorf("server %s does not advertise credit grants for opaque account IDs", server.Name)
	}
	var status proxy.ClaudeCreditStatus
	if err := v2.do(ctx, method, srV2Base+"/admin/accounts/"+id+"/credit", body, &status); err != nil {
		return redactServerRequestError(err, server)
	}
	printKeyCredit(r.out, srV2AccountSelectorPrefix+id, status)
	return nil
}
