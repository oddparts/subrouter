//go:build claudeintegration

package claudecode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"

	"golang.org/x/sys/unix"
)

const (
	terminalTimeout = 12 * time.Second
	outputLimit     = 1 << 20
)

type Client struct {
	binary string
	dir    string
	env    []string
}

func New(t *testing.T, baseURL, token, version string) *Client {
	t.Helper()
	binary := os.Getenv("CLAUDE_CODE_TEST_BINARY")
	if !filepath.IsAbs(binary) {
		t.Fatal("set CLAUDE_CODE_TEST_BINARY to the absolute path of the pinned Claude Code executable")
	}
	dir := t.TempDir()
	settings, err := json.Marshal(map[string]any{
		"hasCompletedOnboarding": true,
		"theme":                  "dark",
		"projects":               map[string]any{dir: map[string]bool{"hasTrustDialogAccepted": true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	client := &Client{binary: binary, dir: dir, env: []string{
		"HOME=" + dir, "TMPDIR=" + dir, "PATH=/usr/bin:/bin", "SHELL=/bin/sh",
		"TERM=xterm-256color", "LANG=C.UTF-8",
		"ANTHROPIC_AUTH_TOKEN=" + token,
		"ANTHROPIC_BASE_URL=" + baseURL,
		"CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1",
		"DISABLE_AUTOUPDATER=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=127.0.0.1",
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := client.command(ctx, "--version")
	cmd.WaitDelay = 2 * time.Second
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("run pinned Claude Code with --version: %v", err)
	}
	if strings.TrimSpace(string(output)) != version+" (Claude Code)" {
		t.Fatalf("pinned Claude Code must report version %s", version)
	}
	return client
}

func (c *Client) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.binary, args...)
	cmd.Dir = c.dir
	cmd.Env = c.env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		err := unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		if errors.Is(err, unix.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return cmd
}

func (c *Client) session(ctx context.Context, args ...string) *exec.Cmd {
	return c.command(ctx, append([]string{"--tools", "", "--strict-mcp-config", "--setting-sources", ""}, args...)...)
}

type process struct {
	done chan struct{}
	err  error
}

func start(t *testing.T, cmd *exec.Cmd, cancel context.CancelFunc) *process {
	t.Helper()
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start Claude Code: %v", err)
	}
	p := &process{done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		cancel()
		<-p.done
	})
	return p
}

type Terminal struct {
	t      *testing.T
	master *os.File
}

func (c *Client) StartTerminal(t *testing.T, args ...string) *Terminal {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open pseudoterminal: %v", err)
	}
	master := os.NewFile(uintptr(fd), "/dev/ptmx")
	t.Cleanup(func() { master.Close() })
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatalf("unlock pseudoterminal: %v", err)
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatalf("get pseudoterminal number: %v", err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open pseudoterminal slave: %v", err)
	}
	defer slave.Close()
	if err := unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: 50, Col: 180}); err != nil {
		t.Fatalf("set pseudoterminal size: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cmd := c.session(ctx, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr.Setctty = true
	start(t, cmd, cancel)
	return &Terminal{t: t, master: master}
}

func (p *Terminal) Send(keys string) {
	p.t.Helper()
	if err := p.master.SetWriteDeadline(time.Now().Add(terminalTimeout)); err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.master.WriteString(keys); err != nil {
		p.t.Fatalf("write to Claude Code terminal: %v", err)
	}
}

var ansiEscape = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)

func VisibleText(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, ansiEscape.ReplaceAllString(text, ""))
}

func (p *Terminal) WaitFor(markers ...string) string {
	p.t.Helper()
	visible, ok := p.WaitForWithin(terminalTimeout, markers...)
	if !ok {
		p.t.Fatalf("Claude Code terminal did not render %q before the deadline", markers)
	}
	return visible
}

func (p *Terminal) WaitForWithin(timeout time.Duration, markers ...string) (string, bool) {
	p.t.Helper()
	if err := p.master.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		p.t.Fatal(err)
	}
	var received strings.Builder
	var buf [32 << 10]byte
	for received.Len() < outputLimit {
		n, err := p.master.Read(buf[:])
		received.Write(buf[:n])
		visible := VisibleText(received.String())
		matched := true
		for _, marker := range markers {
			if !strings.Contains(visible, VisibleText(marker)) {
				matched = false
				break
			}
		}
		if matched {
			return visible, true
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return "", false
		}
		if err != nil {
			p.t.Fatalf("Claude Code terminal did not render %q: %v", markers, err)
		}
	}
	p.t.Fatalf("Claude Code terminal exceeded output limit waiting for %q", markers)
	return "", false
}

type JSONStream struct {
	t       *testing.T
	process *process
	stdin   *os.File
	stdout  *os.File
	encoder *json.Encoder
	lines   *bufio.Scanner
}

func (c *Client) StartJSON(t *testing.T, args ...string) *JSONStream {
	t.Helper()
	childStdin, stdin, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer childStdin.Close()
	t.Cleanup(func() { stdin.Close() })
	stdout, childStdout, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer childStdout.Close()
	t.Cleanup(func() { stdout.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	cmd := c.session(ctx, append([]string{"--print", "--verbose", "--no-session-persistence",
		"--input-format", "stream-json", "--output-format", "stream-json"}, args...)...)
	cmd.Stdin, cmd.Stdout = childStdin, childStdout
	p := start(t, cmd, cancel)
	lines := bufio.NewScanner(stdout)
	lines.Buffer(make([]byte, 4096), outputLimit)
	return &JSONStream{t: t, process: p, stdin: stdin, stdout: stdout, encoder: json.NewEncoder(stdin), lines: lines}
}

func (s *JSONStream) Send(input any) {
	s.t.Helper()
	if err := s.stdin.SetWriteDeadline(time.Now().Add(terminalTimeout)); err != nil {
		s.t.Fatal(err)
	}
	if err := s.encoder.Encode(input); err != nil {
		s.t.Fatalf("send Claude Code stream input: %v", err)
	}
}

func (s *JSONStream) Read(deadline time.Time, event any) {
	s.t.Helper()
	if !time.Now().Before(deadline) {
		s.t.Fatal("Claude Code stream exceeded the turn deadline")
	}
	if err := s.stdout.SetReadDeadline(deadline); err != nil {
		s.t.Fatal(err)
	}
	if !s.lines.Scan() {
		if err := s.lines.Err(); err != nil {
			s.t.Fatalf("read Claude Code stream: %v", err)
		}
		s.t.Fatal("Claude Code stream ended before the expected event")
	}
	if err := json.Unmarshal(s.lines.Bytes(), event); err != nil {
		s.t.Fatalf("decode Claude Code stream event: %T", err)
	}
}

func (s *JSONStream) CloseAndWait() {
	s.t.Helper()
	if err := s.stdin.Close(); err != nil {
		s.t.Fatal(err)
	}
	select {
	case <-s.process.done:
		if s.process.err != nil {
			s.t.Fatalf("Claude Code exited unsuccessfully: %v", s.process.err)
		}
	case <-time.After(5 * time.Second):
		s.t.Fatal("Claude Code did not exit after closing its input")
	}
}
