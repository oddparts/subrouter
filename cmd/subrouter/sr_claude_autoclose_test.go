package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"oddparts.dev/subrouter/internal/agents/claude"
)

func TestCloseInteractiveProcessEndsRunningProcess(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	start := time.Now()
	_ = closeInteractiveProcess(cmd, done)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("close took %v, want fast termination", elapsed)
	}
	if cmd.ProcessState == nil {
		t.Fatal("process state missing after close")
	}
	if cmd.ProcessState.Success() {
		t.Fatal("process should have been signaled, not exited cleanly")
	}
}

func TestClaudeLoginRejectsExistingCredentialAsCompletionEvidence(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"old-access","scopes":["user:inference"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := claudeRunner{store: claude.Store{Dir: t.TempDir()}, out: io.Discard, errOut: io.Discard}
	cmd := exec.Command("sleep", "30")
	if err, closed := runner.runClaudeUntilCredential(context.Background(), cmd, dir); err == nil || closed || cmd.Process != nil {
		t.Fatalf("existing credential accepted: err=%v, closed=%v, process=%v", err, closed, cmd.Process)
	}
}
