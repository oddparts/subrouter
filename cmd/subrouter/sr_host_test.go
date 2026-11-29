package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/accounts"
)

// hostFakeHost plays the SSH host and launchctl for sr host tests.
type hostFakeHost struct {
	mu        sync.Mutex
	calls     [][]string
	stdins    []string
	reachable map[string]bool // pool roots the host reaches directly
	portBusy  bool            // something already answers on the host port
	loaded    bool            // the tunnel LaunchAgent is loaded
	cmuxList  string          // workspace list --json for the one default window
	// cmuxWindows maps window id -> workspace list --json; overrides cmuxList.
	cmuxWindows map[string]string
}

func (h *hostFakeHost) Run(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return h.RunWithEnv(ctx, name, args, nil, stdin, stdout, stderr)
}

func (h *hostFakeHost) RunWithEnv(_ context.Context, name string, args []string, _ []string, stdin io.Reader, stdout, _ io.Writer) error {
	var in []byte
	if stdin != nil {
		in, _ = io.ReadAll(stdin)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, append([]string{name}, args...))
	h.stdins = append(h.stdins, string(in))
	switch name {
	case "cmux":
		return nil
	case "launchctl":
		switch args[0] {
		case "bootstrap":
			h.loaded = true
		case "bootout":
			h.loaded = false
		}
		return nil
	case "ssh":
		script := args[len(args)-1]
		if strings.Contains(script, "/_subrouter/health") {
			if h.probeOK(script) {
				io.WriteString(stdout, "health=ok\n")
			} else {
				io.WriteString(stdout, "health=down\n")
			}
		}
		return nil
	}
	return errors.New("unexpected command " + name)
}

func (h *hostFakeHost) probeOK(script string) bool {
	if strings.Contains(script, "http://127.0.0.1:") {
		return h.loaded || h.portBusy
	}
	for root, ok := range h.reachable {
		if ok && strings.Contains(script, root+"/_subrouter/health") {
			return true
		}
	}
	return false
}

func (h *hostFakeHost) Output(_ context.Context, name string, args []string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, append([]string{name}, args...))
	h.stdins = append(h.stdins, "")
	if name == "cmux" {
		windows := h.cmuxWindows
		if windows == nil {
			windows = map[string]string{"w1": h.cmuxList}
		}
		if args[0] == "list-windows" {
			ids := make([]string, 0, len(windows))
			for id := range windows {
				ids = append(ids, `{"id":"`+id+`"}`)
			}
			return []byte("[" + strings.Join(ids, ",") + "]"), nil
		}
		return []byte(windows[args[len(args)-1]]), nil
	}
	if name == "launchctl" && args[0] == "print" && h.loaded {
		return []byte("state = running"), nil
	}
	return nil, errors.New("not found")
}

func (h *hostFakeHost) commands(name, sub string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.calls {
		if c[0] == name && (sub == "" || (len(c) > 1 && c[1] == sub)) {
			n++
		}
	}
	return n
}

func (h *hostFakeHost) sshScripts() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, c := range h.calls {
		if c[0] == "ssh" {
			out = append(out, c[len(c)-1])
		}
	}
	return out
}

func setupHostTest(t *testing.T, serverURL string) (srRunner, *hostFakeHost, *bytes.Buffer, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SUBROUTER_SERVER", "")
	t.Setenv("SUBROUTER_CODEX_SERVER", "")
	t.Setenv("SUBROUTER_CLOUD_CONFIG", filepath.Join(home, "cloud.json"))
	store := accounts.DefaultCodexStore()
	if err := os.MkdirAll(store.StoreDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	servers := `{"servers":[{"name":"pool-a","url":"` + serverURL + `"}],"default":"pool-a"}`
	if err := os.WriteFile(filepath.Join(store.StoreDir(), "servers.json"), []byte(servers), 0o600); err != nil {
		t.Fatal(err)
	}
	agents := filepath.Join(home, "Library", "LaunchAgents")
	oldAgents, oldGOOS := hostLaunchAgentsDir, hostGOOS
	hostLaunchAgentsDir = func() (string, error) { return agents, nil }
	hostGOOS = "darwin"
	t.Cleanup(func() {
		hostLaunchAgentsDir, hostGOOS = oldAgents, oldGOOS
	})
	fake := &hostFakeHost{reachable: map[string]bool{}}
	var out bytes.Buffer
	return srRunner{store: store, out: &out, errOut: &out, cmd: fake}, fake, &out, agents
}

func TestParseHostVisibility(t *testing.T) {
	version, rollout := parseHostVisibility("health=ok\nversion=v0.1.141\nrollout=canary 25%\n")
	if version != "v0.1.141" || rollout != "canary 25%" {
		t.Fatalf("visibility = %q, %q", version, rollout)
	}
}

func seedAttachedTunnel(t *testing.T, runner srRunner, fake *hostFakeHost, agents string) {
	t.Helper()
	label := "ai.manaflow.subrouter.host.devbox"
	if err := os.MkdirAll(agents, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agents, label+".plist"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	file := attachedHostsFile{Hosts: []attachedHost{{
		SSHHost: "devbox", Route: hostRouteTunnel, Server: "pool-a",
		URL: "http://127.0.0.1:31415", TunnelLabel: label,
	}}}
	if err := runner.hostStore().save(file); err != nil {
		t.Fatal(err)
	}
	fake.loaded = true
}

func TestHostDetachStopsTunnelAndForgetsHost(t *testing.T) {
	runner, fake, out, agents := setupHostTest(t, "http://127.0.0.1:31415")
	seedAttachedTunnel(t, runner, fake, agents)
	if err := runner.run(context.Background(), []string{"host", "detach", "devbox"}); err != nil {
		t.Fatalf("detach: %v\n%s", err, out)
	}
	if fake.loaded {
		t.Fatalf("tunnel still loaded")
	}
	if _, err := os.Stat(filepath.Join(agents, "ai.manaflow.subrouter.host.devbox.plist")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plist left behind")
	}
	scripts := fake.sshScripts()
	if last := scripts[len(scripts)-1]; !strings.Contains(last, "remove") || !strings.Contains(last, "pool-a") {
		t.Fatalf("detach did not remove the host entry: %s", last)
	}
	state, err := runner.hostStore().load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.find("devbox"); ok {
		t.Fatalf("host still recorded")
	}
	// Detaching again is a no-op.
	if err := runner.run(context.Background(), []string{"host", "detach", "devbox"}); err != nil {
		t.Fatal(err)
	}
}

func TestHostStatusReportsRouteAndHealth(t *testing.T) {
	runner, fake, out, agents := setupHostTest(t, "http://127.0.0.1:31415")
	seedAttachedTunnel(t, runner, fake, agents)
	out.Reset()
	if err := runner.run(context.Background(), []string{"host", "status"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"devbox: pool-a through this machine's tunnel", "tunnel:  running", "pool:    ok"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("status missing %q:\n%s", want, out)
		}
	}
}

func TestWithHostRouteNamesTheTunnel(t *testing.T) {
	marker := hostAttachMarker{Pool: "pool-a", Route: hostRouteTunnel, Via: "Laptop"}
	live := sessionStatusView{AccountID: "a1", Label: "bob@example.com"}
	line := renderSessionStatus(live, time.Now())
	if got := withHostRoute(line, live, marker, true); got != line {
		t.Fatalf("live = %q", got)
	}
	down := sessionStatusView{Stale: true, Unreachable: true}
	if got := withHostRoute(renderSessionStatus(down, time.Now()), down, marker, true); got != "sr: pool unreachable · Laptop tunnel down" {
		t.Fatalf("down = %q", got)
	}
	stale := sessionStatusView{AccountID: "a1", Label: "bob@example.com", Stale: true, Unreachable: true}
	if got := withHostRoute("sr: bob@example.com · (stale)", stale, marker, true); got != "sr: bob@example.com · (stale) · Laptop tunnel down" {
		t.Fatalf("stale = %q", got)
	}
	// Data that is only old because the session sat idle, or a lookup the
	// server refused, says nothing about the tunnel.
	idle := sessionStatusView{AccountID: "a1", Label: "bob@example.com", Stale: true, StaleNote: "account 6m old"}
	if got := withHostRoute("sr: bob@example.com · account 6m old", idle, marker, true); got != "sr: bob@example.com · account 6m old" {
		t.Fatalf("idle = %q", got)
	}
	refused := sessionStatusView{Stale: true, Denied: true}
	if got := withHostRoute("sr: account unknown (server refused the session lookup)", refused, marker, true); got != "sr: account unknown (server refused the session lookup)" {
		t.Fatalf("refused = %q", got)
	}
	direct := hostAttachMarker{Route: hostRouteDirect, Via: "Laptop"}
	if got := withHostRoute(line, live, direct, true); got != line {
		t.Fatalf("direct route changed the line: %q", got)
	}
	if got := withHostRoute(line, live, hostAttachMarker{}, false); got != line {
		t.Fatalf("unattached machine changed the line: %q", got)
	}
}

func TestServerHeadingShowsAttachedRoute(t *testing.T) {
	runner, _, _, _ := setupHostTest(t, "http://127.0.0.1:31415")
	server := srServerConfig{Name: "pool-a", URL: "http://127.0.0.1:31415"}
	if got := runner.serverHeading(server); got != "Server: pool-a (http://127.0.0.1:31415)" {
		t.Fatalf("unattached heading = %q", got)
	}
	marker := `{"pool":"pool-a","route":"tunnel","via":"Laptop","url":"http://127.0.0.1:31415"}`
	if err := os.WriteFile(filepath.Join(runner.store.StoreDir(), hostAttachMarkerFile), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	want := "Server: pool-a (http://127.0.0.1:31415) · via a reverse tunnel from Laptop (down while Laptop sleeps)"
	if got := runner.serverHeading(server); got != want {
		t.Fatalf("heading = %q", got)
	}
	other := srServerConfig{Name: "other", URL: "http://127.0.0.1:31415"}
	if got := runner.serverHeading(other); strings.Contains(got, "tunnel") {
		t.Fatalf("marker leaked onto another server: %q", got)
	}
}

func TestExplainHostRouteErrorNamesTheTunnel(t *testing.T) {
	runner, _, _, _ := setupHostTest(t, "http://127.0.0.1:31415")
	refused := errors.New(`Get "http://127.0.0.1:31415/_subrouter/usage-status": dial tcp 127.0.0.1:31415: connect: connection refused`)
	if got := runner.explainHostRouteError(refused); got != refused {
		t.Fatalf("unattached machine changed the error: %v", got)
	}
	marker := `{"pool":"pool-a","route":"tunnel","via":"Laptop","url":"http://127.0.0.1:31415"}`
	if err := os.WriteFile(filepath.Join(runner.store.StoreDir(), hostAttachMarkerFile), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	got := runner.explainHostRouteError(refused)
	if !errors.Is(got, refused) || !strings.Contains(got.Error(), "reverse tunnel from Laptop, which is down") {
		t.Fatalf("got %v", got)
	}
	other := errors.New("dial tcp 10.0.0.1:443: connect: connection refused")
	if got := runner.explainHostRouteError(other); got != other {
		t.Fatalf("unrelated error changed: %v", got)
	}
}
