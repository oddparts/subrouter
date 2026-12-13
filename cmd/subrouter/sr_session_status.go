package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"text/tabwriter"
	"time"

	"oddparts.dev/subrouter/internal/proxy"
	"oddparts.dev/subrouter/session"
)

type serverSessionAssignment struct {
	session.Assignment
	Active bool               `json:"active"`
	Retry  *proxy.RetryStatus `json:"retry,omitempty"`
}

func (r srRunner) sessions(ctx context.Context, args []string, source credentialSource) error {
	flags := flag.NewFlagSet("sr sessions", flag.ContinueOnError)
	flags.SetOutput(r.errOut)
	all := flags.Bool("all", false, "include sessions older than a day")
	jsonOutput := flags.Bool("json", false, "print machine-readable JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("usage: sr sessions [--all] [--json]")
	}

	var server srServerConfig
	var remote bool
	var err error
	if explicitServerTarget() != "" || (source == credentialSourceNamedServer && !explicitLocalStateAuthority()) {
		server, remote, err = r.selectedRemoteServer()
		if err != nil {
			return err
		}
	}
	if !remote {
		server, err = r.readyLocalServingServer(ctx)
		if err != nil {
			return err
		}
	}
	baseURL, err := serverControlBaseURL(server)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/_subrouter/sessions", nil)
	if err != nil {
		return redactServerRequestError(err, server)
	}
	addServerAdminAuth(req, server)
	client, err := r.securedRequestClientForServer(server, baseURL, 10*time.Second)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return redactServerRequestError(err, server)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("server sessions failed: %s", res.Status)
	}
	rows := make([]serverSessionAssignment, 0)
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&rows); err != nil {
		return err
	}

	now := time.Now()
	if !*all {
		recent := rows[:0]
		for _, row := range rows {
			if row.Active || now.Sub(row.UpdatedAt) <= 24*time.Hour {
				recent = append(recent, row)
			}
		}
		rows = recent
	}
	if *jsonOutput {
		encoder := json.NewEncoder(r.out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(rows)
	}
	if len(rows) == 0 {
		_, err := fmt.Fprintln(r.out, "No recent server session assignments. Use --all for older sessions.")
		return err
	}

	table := tabwriter.NewWriter(r.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "AGENT\tSESSION\tACCOUNT\tSTATE\tLAST SEEN")
	for _, row := range rows {
		state := "idle"
		if row.Active {
			state = "active"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n",
			row.AgentType, row.SessionID, row.AccountID, state, shortAgo(now.Sub(row.UpdatedAt)))
	}
	return table.Flush()
}
