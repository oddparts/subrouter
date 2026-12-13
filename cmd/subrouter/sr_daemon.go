package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"oddparts.dev/subrouter/internal/accounts"
)

const srDaemonHelp = `sr daemon - Inspect or bind an explicitly started local server

Usage:
  sr daemon status
  sr daemon bind-state <absolute-state-dir> --local-data-socket PATH [--if-current-absent]
                       [--if-current-sha256 SHA --if-current-mode MODE]
  sr daemon unbind-state
`

func runDaemonCommand(
	ctx context.Context,
	args []string,
	store accounts.CodexStore,
	out io.Writer,
) error {
	if len(args) == 0 {
		args = []string{"status"}
	}
	switch args[0] {
	case "status":
		return runServerHealth(ctx, out)
	case "bind-state":
		if len(args) < 2 {
			return fmt.Errorf("usage: sr daemon bind-state <absolute-state-dir> --local-data-socket PATH [--if-current-absent | --if-current-sha256 SHA --if-current-mode MODE]")
		}
		expectation, err := parseLocalServingStoreExpectation(args[2:])
		if err != nil {
			return err
		}
		if expectation.LocalDataSocket == "" {
			return errors.New("bind-state requires --local-data-socket")
		}
		return bindLocalServingStoreIfCurrent(ctx, args[1], store, out, expectation)
	case "unbind-state":
		if len(args) != 1 {
			return fmt.Errorf("usage: sr daemon unbind-state")
		}
		return unbindLocalServingStore(store, out)
	case "help", "-h", "--help":
		fmt.Fprint(out, srDaemonHelp)
		return nil
	default:
		return fmt.Errorf("unknown daemon command %q\n%s", args[0], srDaemonHelp)
	}
}
