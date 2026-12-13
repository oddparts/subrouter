package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"oddparts.dev/subrouter/internal/buildversion"
)

// doctorTeamPlistGlob finds team LaunchDaemons; tests point it at a temp dir.
var doctorTeamPlistGlob = teamLaunchDaemonGlob

func doctorVersionChecks(health doctorHealthView, ok, local bool) []doctorCheck {
	program := programBase()
	cli := buildversion.Version()
	fix := fmt.Sprintf("update the CLI with '%s update' or update the server", program)
	var teamPlists []string
	if local {
		teamPlists, _ = filepath.Glob(doctorTeamPlistGlob)
		if len(teamPlists) > 0 {
			fix = "migrate this team host to an Ansible-managed container"
		}
	}
	var checks []doctorCheck
	server := health.Version
	switch {
	case !ok:
		checks = append(checks, doctorCheck{"ok", "version", fmt.Sprintf("CLI %s (server unreachable)", displayVersion(cli))})
	case server == "":
		checks = append(checks, doctorCheck{"warn", "version", fmt.Sprintf("CLI %s; the server predates version reporting; %s", displayVersion(cli), fix)})
	case sameVersion(cli, server):
		checks = append(checks, doctorCheck{"ok", "version", fmt.Sprintf("%s (CLI and server)", displayVersion(cli))})
	default:
		checks = append(checks, doctorCheck{"warn", "version", fmt.Sprintf("CLI %s, server %s; %s", displayVersion(cli), displayVersion(server), fix)})
	}
	clientInfo := buildversion.Get()
	if strings.Contains(clientInfo.Mainline, "local") || clientInfo.Mainline == "unknown" {
		checks = append(checks, doctorCheck{"warn", "client build provenance", fmt.Sprintf("CLI %s (%s); run '%s update'", displayVersion(cli), clientInfo.Mainline, program)})
	}
	if ok && (health.Build.Mainline == "unknown" || strings.Contains(health.Build.Mainline, "local")) {
		checks = append(checks, doctorCheck{"warn", "build provenance", fmt.Sprintf("server %s (%s); deploy a stamped release before promoting it", displayVersion(server), health.Build.Mainline)})
	} else if ok && health.Build.Mainline != "" {
		checks = append(checks, doctorCheck{"ok", "build provenance", fmt.Sprintf("%s at %s", displayVersion(server), health.Build.Mainline)})
	}
	if text := releaseStatusText(health.Release, time.Now()); ok && text != "" {
		status := "ok"
		if health.Release.State == "rolled_back" || health.Release.State == "aborted" {
			status = "warn"
		}
		checks = append(checks, doctorCheck{status, "release", text})
	}

	for _, plist := range teamPlists {
		label := strings.TrimSuffix(filepath.Base(plist), ".plist")
		sentinel := plist + ".supervisor-transaction/upgrade-inhibited"
		if _, err := os.Lstat(sentinel); err != nil {
			checks = append(checks, doctorCheck{"ok", "autoupdate", fmt.Sprintf("%s installs new releases", label)})
			continue
		}
		reason := firstLine(sentinel)
		switch {
		case strings.HasPrefix(reason, "pinned at "):
			checks = append(checks, doctorCheck{"ok", "autoupdate", fmt.Sprintf("%s %s", label, strings.SplitN(reason, ";", 2)[0])})
		case reason == "":
			checks = append(checks, doctorCheck{"warn", "autoupdate", fmt.Sprintf("%s paused by %s", label, sentinel)})
		default:
			checks = append(checks, doctorCheck{"warn", "autoupdate", fmt.Sprintf("%s paused: %s", label, reason)})
		}
	}
	return checks
}

type doctorHealthView struct {
	Version string              `json:"version"`
	Release *releaseStateView   `json:"release"`
	Build   buildVisibilityView `json:"build"`
}

func readDoctorHealth(ctx context.Context, client *http.Client, baseURL string) (health doctorHealthView, ok bool) {
	healthURL, err := healthURLFor(baseURL)
	if err != nil {
		return health, false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, healthURL, nil)
	if err != nil {
		return health, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return health, false
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&health)
	return health, resp.StatusCode == http.StatusOK
}

// firstLine returns the first line of path, or "" when it cannot be read (the
// team sentinel is root-only).
func firstLine(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	if scanner.Scan() {
		return strings.TrimSpace(scanner.Text())
	}
	return ""
}
