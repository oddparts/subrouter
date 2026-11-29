package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

type hostRoute string

const (
	hostRouteTeam   hostRoute = "team"
	hostRouteDirect hostRoute = "direct"
	hostRouteTunnel hostRoute = "tunnel"
)

// Test seams.
var (
	hostLaunchAgentsDir = func() (string, error) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "LaunchAgents"), nil
	}
	hostGOOS = runtime.GOOS
	hostNow  = time.Now
)

type attachedHost struct {
	SSHHost string    `json:"sshHost"`
	Route   hostRoute `json:"route"`
	// Server is the servers.json entry written on the host (direct/tunnel).
	Server string `json:"server,omitempty"`
	// URL is the pool as the host reaches it.
	URL         string    `json:"url,omitempty"`
	TeamID      string    `json:"teamId,omitempty"`
	TunnelLabel string    `json:"tunnelLabel,omitempty"`
	AttachedAt  time.Time `json:"attachedAt"`
}

type attachedHostsFile struct {
	Hosts []attachedHost `json:"hosts"`
}

type hostStore struct{ Path string }

func (r srRunner) hostStore() hostStore {
	return hostStore{Path: filepath.Join(r.store.StoreDir(), "hosts.json")}
}

func (s hostStore) load() (attachedHostsFile, error) {
	body, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return attachedHostsFile{}, nil
	}
	if err != nil {
		return attachedHostsFile{}, err
	}
	var file attachedHostsFile
	if err := json.Unmarshal(body, &file); err != nil {
		return attachedHostsFile{}, fmt.Errorf("read %s: %w", s.Path, err)
	}
	return file, nil
}

func (s hostStore) save(file attachedHostsFile) error {
	sort.Slice(file.Hosts, func(i, j int) bool { return file.Hosts[i].SSHHost < file.Hosts[j].SSHHost })
	body, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, append(body, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

func (f attachedHostsFile) find(host string) (attachedHost, bool) {
	for _, h := range f.Hosts {
		if h.SSHHost == host {
			return h, true
		}
	}
	return attachedHost{}, false
}

func (f *attachedHostsFile) put(host attachedHost) {
	for i := range f.Hosts {
		if f.Hosts[i].SSHHost == host.SSHHost {
			f.Hosts[i] = host
			return
		}
	}
	f.Hosts = append(f.Hosts, host)
}

func (f *attachedHostsFile) remove(host string) {
	out := f.Hosts[:0]
	for _, h := range f.Hosts {
		if h.SSHHost != host {
			out = append(out, h)
		}
	}
	f.Hosts = out
}

const srHostHelp = `Inspect or detach previously attached hosts.

Usage:
  sr host status [<ssh-host>]
  sr host watch [--interval 1m] [--once] [--no-cmux]
  sr host detach <ssh-host>
`

func (r srRunner) host(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(r.out, srHostHelp)
		return nil
	}
	switch args[0] {
	case "attach", "add":
		return fmt.Errorf("configure the client with subrouter server add <name> --url <server-url> on that machine")
	case "status", "list", "ls":
		if len(args) > 2 {
			return fmt.Errorf("usage: sr host status [<ssh-host>]")
		}
		return r.hostStatus(ctx, args[1:])
	case "watch":
		return r.hostWatch(ctx, args[1:])
	case "detach", "remove", "rm":
		if len(args) != 2 {
			return fmt.Errorf("usage: sr host detach <ssh-host>")
		}
		return r.hostDetach(ctx, args[1])
	case "help", "-h", "--help":
		fmt.Fprint(r.out, srHostHelp)
		return nil
	default:
		return fmt.Errorf("unknown host command %q\n%s", args[0], srHostHelp)
	}
}

func validSSHHost(host string) error {
	host = strings.TrimSpace(host)
	if host == "" || strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\n'\"`$;&|<>\\") {
		return fmt.Errorf("invalid ssh host %q", host)
	}
	return nil
}

func hostLaunchDomain() string {
	return "gui/" + strconv.Itoa(os.Getuid())
}

func (r srRunner) hostTunnelLoaded(ctx context.Context, label string) bool {
	_, err := r.commandRunner().Output(ctx, "launchctl", []string{"print", hostLaunchDomain() + "/" + label})
	return err == nil
}

func (r srRunner) hostStopTunnel(ctx context.Context, label string) error {
	if label == "" || hostGOOS != "darwin" {
		return nil
	}
	if r.hostTunnelLoaded(ctx, label) {
		if err := r.commandRunner().Run(ctx, "launchctl", []string{"bootout", hostLaunchDomain() + "/" + label}, nil, io.Discard, r.errOut); err != nil {
			return err
		}
	}
	agents, err := hostLaunchAgentsDir()
	if err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(agents, label+".plist")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (r srRunner) hostDetach(ctx context.Context, host string) error {
	if err := validSSHHost(host); err != nil {
		return err
	}
	store := r.hostStore()
	state, err := store.load()
	if err != nil {
		return err
	}
	attached, ok := state.find(host)
	if !ok {
		fmt.Fprintf(r.out, "%s is not attached.\n", host)
		return nil
	}
	var script string
	switch attached.Route {
	case hostRouteTeam:
		script = hostSRCommand("logout")
	default:
		script = hostServerRemoveScript(attached.Server, attached.URL)
	}
	script += "\n" + hostRemoveMarkerScript()
	if err := r.hostSSH(ctx, host, script, nil, r.out); err != nil {
		// The local half (tunnel, record) still comes down so a host that is
		// gone for good can be detached.
		fmt.Fprintf(r.errOut, "warning: could not clean up %s: %v\n", host, err)
	}
	if attached.Route == hostRouteTunnel {
		if err := r.hostStopTunnel(ctx, attached.TunnelLabel); err != nil {
			return fmt.Errorf("stop tunnel %s: %w", attached.TunnelLabel, err)
		}
	}
	state.remove(host)
	if err := store.save(state); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "Detached %s.\n", host)
	return nil
}

func (r srRunner) hostStatus(ctx context.Context, args []string) error {
	state, err := r.hostStore().load()
	if err != nil {
		return err
	}
	hosts := state.Hosts
	if len(args) == 1 {
		h, ok := state.find(args[0])
		if !ok {
			return fmt.Errorf("%s is not attached", args[0])
		}
		hosts = []attachedHost{h}
	}
	if len(hosts) == 0 {
		fmt.Fprintln(r.out, "No hosts attached.")
		return nil
	}
	for i, h := range hosts {
		if i > 0 {
			fmt.Fprintln(r.out)
		}
		switch h.Route {
		case hostRouteTeam:
			fmt.Fprintf(r.out, "%s: team %s (leases credentials itself)\n", h.SSHHost, h.TeamID)
		case hostRouteDirect:
			fmt.Fprintf(r.out, "%s: %s directly at %s\n", h.SSHHost, h.Server, h.URL)
		default:
			fmt.Fprintf(r.out, "%s: %s through this machine's tunnel at %s\n", h.SSHHost, h.Server, h.URL)
		}
		if h.Route == hostRouteTunnel {
			tunnelState := "stopped"
			if r.hostTunnelLoaded(ctx, h.TunnelLabel) {
				tunnelState = "running"
			}
			fmt.Fprintf(r.out, "  tunnel:  %s (%s)\n", tunnelState, h.TunnelLabel)
		}
		out, err := r.hostSSHOutput(ctx, h.SSHHost, hostStatusScript(codexProxyRootURL(h.URL)))
		if err != nil {
			fmt.Fprintf(r.out, "  host:    unreachable (%v)\n", err)
			continue
		}
		installed, health := parseHostStatus(out)
		if installed == "" {
			installed = "unknown"
		}
		fmt.Fprintf(r.out, "  sr:      %s\n", installed)
		fmt.Fprintf(r.out, "  pool:    %s\n", health)
	}
	return nil
}

func parseHostVisibility(out string) (version, rollout string) {
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "version="):
			version = strings.TrimPrefix(line, "version=")
		case strings.HasPrefix(line, "rollout="):
			rollout = strings.TrimPrefix(line, "rollout=")
		}
	}
	return version, rollout
}

func parseHostStatus(out string) (installed, health string) {
	health = "down"
	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "installed="):
			installed = strings.TrimPrefix(line, "installed=")
		case line == "health=ok":
			health = "ok"
		}
	}
	return installed, health
}

const hostClient = `"$HOME/.local/bin/sr"`

func hostSRCommand(args ...string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, shellQuote(arg))
	}
	return hostClient + " " + strings.Join(quoted, " ")
}

// hostProbeScript prints health=ok once the pool answers, trying for up to
// attempts seconds.
func hostProbeScript(root string, attempts int) string {
	return strings.Join([]string{
		"i=0",
		fmt.Sprintf("while [ \"$i\" -lt %d ]; do", attempts),
		"  if curl -fsS --connect-timeout 5 -m 30 -o /dev/null " + shellQuote(root+"/_subrouter/health") + " 2>/dev/null; then echo health=ok; exit 0; fi",
		"  i=$((i+1))",
		fmt.Sprintf("  [ \"$i\" -lt %d ] && sleep 1", attempts),
		"done",
		"echo health=down",
	}, "\n")
}

// hostServerRemoveScript removes the entry attach wrote, but only while it
// still points where attach left it.
func hostServerRemoveScript(name, hostURL string) string {
	return strings.Join([]string{
		"set -eu",
		`file="$HOME/.subrouter/codex/servers.json"`,
		`if [ -f "$file" ] && grep -qF ` + shellQuote(`"url": "`+hostURL+`"`) + ` "$file"; then`,
		"  " + hostSRCommand("server", "remove", name),
		"else",
		"  echo " + shellQuote("no "+name+" entry at "+hostURL+" on this host; leaving servers.json alone"),
		"fi",
	}, "\n")
}

func hostStatusScript(root string) string {
	return strings.Join([]string{
		`if version=$(` + hostClient + ` version 2>/dev/null); then printf "installed=%s\n" "$version"; fi`,
		hostProbeScript(root, 1),
		`health_json=$(curl -fsS --connect-timeout 5 -m 30 "` + root + `/_subrouter/health" 2>/dev/null || true)`,
		`if [ -n "$health_json" ]; then printf '%s\n' "$health_json" | sed -n 's/.*"version":"\([^" ]*\)".*/version=\1/p; s/.*"state":"\([^" ]*\)".*"weight":\([0-9][0-9]*\).*/rollout=\1 \2%/p'; fi`,
	}, "\n")
}

func (r srRunner) hostSSH(ctx context.Context, host, script string, stdin io.Reader, stdout io.Writer) error {
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ControlPath=none",
		"-o", "ConnectTimeout=20",
		host,
		// The login shell may not be POSIX (fish), so run the script with sh.
		"sh -c " + shellQuote(script),
	}
	return r.commandRunner().Run(ctx, "ssh", args, stdin, stdout, r.errOut)
}

func (r srRunner) hostSSHOutput(ctx context.Context, host, script string) (string, error) {
	var out bytes.Buffer
	err := r.hostSSH(ctx, host, script, nil, &out)
	return out.String(), err
}

// hostAttachMarker is written on the host by attach so tools running there
// (sr status, the Claude status line) can say how the pool is reached. A
// session on a tunneled host otherwise sees only API errors when the machine
// carrying the tunnel sleeps.
type hostAttachMarker struct {
	Pool       string    `json:"pool,omitempty"`
	Route      hostRoute `json:"route"`
	Via        string    `json:"via"`
	URL        string    `json:"url,omitempty"`
	AttachedAt time.Time `json:"attachedAt"`
}

const hostAttachMarkerFile = "host-attach.json"

func loadHostAttachMarker(storeDir string) (hostAttachMarker, bool) {
	body, err := os.ReadFile(filepath.Join(storeDir, hostAttachMarkerFile))
	if err != nil {
		return hostAttachMarker{}, false
	}
	var marker hostAttachMarker
	if json.Unmarshal(body, &marker) != nil || marker.Route == "" {
		return hostAttachMarker{}, false
	}
	return marker, true
}

func hostLocalName() string {
	name, err := os.Hostname()
	if err != nil || strings.TrimSpace(name) == "" {
		return "the attaching machine"
	}
	if i := strings.IndexByte(name, '.'); i > 0 {
		name = name[:i]
	}
	return name
}

// describe is the suffix for "Server: ..." headings on the host.
func (m hostAttachMarker) describe() string {
	switch m.Route {
	case hostRouteTunnel:
		return "via a reverse tunnel from " + m.Via + " (down while " + m.Via + " sleeps)"
	case hostRouteDirect:
		return "direct, attached from " + m.Via
	case hostRouteTeam:
		return "team lease, attached from " + m.Via
	}
	return ""
}

// withHostRoute adds the route to a pooled session's status line. Only the
// tunnel is worth the space: it is the route that fails for reasons outside
// the host.
func withHostRoute(line string, view sessionStatusView, marker hostAttachMarker, ok bool) string {
	if !ok || marker.Route != hostRouteTunnel {
		return line
	}
	// A working tunnel is the normal case and needs no mention; a failed
	// lookup behind one is most likely that tunnel's machine asleep or
	// offline. Data that is merely old (the session sat idle) or a refused
	// lookup says nothing about the tunnel.
	down := marker.Via + " tunnel down"
	switch {
	case view.Unreachable && view.AccountID == "":
		return "sr: pool unreachable · " + down
	case view.Unreachable:
		return line + " · " + down
	default:
		return line
	}
}

func (r srRunner) serverHeading(server srServerConfig) string {
	heading := fmt.Sprintf("Server: %s (%s)", server.Name, redactedServerURL(server.URL))
	if marker, ok := loadHostAttachMarker(r.store.StoreDir()); ok && marker.Pool == server.Name && marker.URL == strings.TrimRight(server.URL, "/") {
		heading += " · " + marker.describe()
	}
	return heading
}

func hostRemoveMarkerScript() string {
	return `rm -f "$HOME/.subrouter/codex/` + hostAttachMarkerFile + `"`
}

// explainHostRouteError names the likely cause when a tunneled host cannot
// reach its pool: the machine carrying the tunnel is asleep or offline.
func (r srRunner) explainHostRouteError(err error) error {
	if err == nil {
		return nil
	}
	marker, ok := loadHostAttachMarker(r.store.StoreDir())
	if !ok || marker.Route != hostRouteTunnel || marker.URL == "" {
		return err
	}
	parsed, perr := url.Parse(marker.URL)
	if perr != nil || parsed.Host == "" {
		return err
	}
	text := err.Error()
	if !strings.Contains(text, parsed.Host) || !strings.Contains(text, "connection refused") {
		return err
	}
	return fmt.Errorf("%w\nthis machine reaches pool %s through a reverse tunnel from %s, which is down (asleep or offline?); on %s run: sr host status", err, marker.Pool, marker.Via, marker.Via)
}
