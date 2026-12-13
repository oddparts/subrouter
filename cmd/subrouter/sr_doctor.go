package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"oddparts.dev/subrouter/internal/accounts"
)

// doctorCheck is one diagnosed condition. Status is "ok", "warn" or "fail".
type doctorCheck struct {
	status string
	title  string
	detail string
}

// runDoctor checks credential storage, server health, and account enrollment.
func runDoctor(ctx context.Context, store accounts.CodexStore, out io.Writer) error {
	checks := []doctorCheck{}
	client := fallbackHTTPClient()
	runner := srRunner{store: store, client: client, out: io.Discard, errOut: io.Discard}
	config, configErr := loadRoutingConfig()
	local := localBaseURL()
	localSelected := explicitLocalServerTarget() ||
		(explicitServerTarget() == "" && config.EffectiveCredentialSource() == credentialSourceLocal)

	switch {
	case configErr != nil:
		checks = append(checks, doctorCheck{"fail", "credential storage", configErr.Error()})
	case localSelected:
		checks = append(checks, doctorCheck{"ok", "credential storage", fmt.Sprintf("local (%s)", store.StoreDir())})
	default:
		checks = append(checks, doctorCheck{"ok", "credential storage", "named server"})
	}

	health, localOK := readDoctorHealth(ctx, client, local)
	localAddress := redactedServerURL(local)
	switch {
	case localOK:
		checks = append(checks, doctorCheck{"ok", "local server", localAddress})
	case localSelected:
		checks = append(checks, doctorCheck{"fail", "local server", fmt.Sprintf("%s unreachable. Start it with '%s serve'.", localAddress, programBase())})
	default:
		checks = append(checks, doctorCheck{"warn", "local server", localAddress + " unreachable"})
	}

	var remoteSelected bool
	healthOK := localOK
	if localSelected {
		if localOK {
			checks = append(checks, doctorCheck{"ok", "provider egress", "this machine via the local server"})
		} else {
			checks = append(checks, doctorCheck{"fail", "provider egress", "local credential storage requires the local server"})
		}
	} else {
		server, selected, err := runner.selectedRemoteServer()
		switch {
		case err != nil:
			checks = append(checks, doctorCheck{"fail", "configured server", err.Error()})
		case !selected:
			checks = append(checks, doctorCheck{"warn", "configured server", "no named server selected"})
		default:
			remoteSelected = true
			health, healthOK = readDoctorHealth(ctx, runner.serverRequestClient(server, fallbackProbeTimeout), server.URL)
			if healthOK {
				checks = append(checks, doctorCheck{"ok", "configured server", server.Name})
			} else {
				checks = append(checks, doctorCheck{"fail", "configured server", fmt.Sprintf("%s unreachable", server.Name)})
			}
			checks = append(checks, remoteAccountImportCheck(ctx, runner, server))
		}
	}
	checks = append(checks, doctorVersionChecks(health, healthOK, !remoteSelected)...)

	if localSelected || (!remoteSelected && localCodexStoreServesLegacy(store)) {
		checks = append(checks, codexIsolationDoctorCheck(store))
		list, listErr := store.List()
		switch {
		case listErr != nil:
			checks = append(checks, doctorCheck{"fail", "accounts", listErr.Error()})
		case len(list) == 0:
			checks = append(checks, doctorCheck{"fail", "accounts", fmt.Sprintf("none stored. Run '%s add'.", programBase())})
		default:
			checks = append(checks, doctorCheck{"ok", "accounts", fmt.Sprintf("%d stored", len(list))})
		}
	}

	failed := false
	for _, check := range checks {
		fmt.Fprintf(out, "%s  %-20s %s\n", doctorMark(check.status), check.title, check.detail)
		if check.status == "fail" {
			failed = true
		}
	}
	if failed {
		return errors.New("doctor found a blocking problem")
	}
	return nil
}

// remoteAccountImportCheck runs the same preflight as sr add.
func remoteAccountImportCheck(ctx context.Context, runner srRunner, server srServerConfig) doctorCheck {
	if err := runner.ensureServerAccountImportAvailable(ctx, server); err != nil {
		return doctorCheck{"fail", "server account import", err.Error()}
	}
	return doctorCheck{"ok", "server account import", server.Name}
}

func doctorMark(status string) string {
	switch status {
	case "ok":
		return "ok  "
	case "warn":
		return "warn"
	default:
		return "FAIL"
	}
}

// programBase is the invoked binary name, so help text matches how the user
// actually called it (sr, cx or subrouter).
func programBase() string {
	base := filepath.Base(os.Args[0])
	if strings.TrimSpace(base) == "" || base == "." {
		return "sr"
	}
	return base
}
