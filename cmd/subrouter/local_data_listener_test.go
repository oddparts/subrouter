package main

import (
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func privateSocketTempRoot(t *testing.T) string {
	t.Helper()
	if info, err := os.Stat("/private/tmp"); err == nil && info.IsDir() {
		return "/private/tmp"
	}
	return os.TempDir()
}

func TestOpenPrivateLocalDataListenerPermissionsAndStaleSafety(t *testing.T) {
	directory, err := os.MkdirTemp(privateSocketTempRoot(t), "sr-socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	socket := filepath.Join(directory, "data.sock")
	listener, err := openPrivateLocalDataListener(socket)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(socket)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket mode = %v, want mode-0600 socket", info.Mode())
	}
	_ = listener.Close()
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := os.Chmod(socket, 0o666); err != nil {
		t.Fatal(err)
	}
	_ = stale.Close()
	if _, err := openPrivateLocalDataListener(socket); err == nil || !strings.Contains(err.Error(), "refuse unsafe stale socket") {
		t.Fatalf("unsafe stale socket open = %v", err)
	}
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("unsafe stale socket was removed: %v", err)
	}
}

func TestPrivateLocalDataListenerLifetimeLockRejectsSecondOwner(t *testing.T) {
	directory, err := os.MkdirTemp(privateSocketTempRoot(t), "sr-lock-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	socket := filepath.Join(directory, "data.sock")
	first, err := openPrivateLocalDataListener(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	before, err := os.Lstat(socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openPrivateLocalDataListener(socket); err == nil || !strings.Contains(err.Error(), "already owned") {
		t.Fatalf("second opener = %v", err)
	}
	after, err := os.Lstat(socket)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("second opener replaced the live socket")
	}
}

func TestPrivateLocalDataListenerDoesNotUnlinkSuccessor(t *testing.T) {
	directory, err := os.MkdirTemp(privateSocketTempRoot(t), "sr-successor-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	socket := filepath.Join(directory, "data.sock")
	first, err := openPrivateLocalDataListener(socket)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(socket, socket+".old"); err != nil {
		t.Fatal(err)
	}
	successor, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	successor.SetUnlinkOnClose(false)
	if err := os.Chmod(socket, 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Lstat(socket)
	_ = first.Close()
	after, err := os.Lstat(socket)
	if err != nil {
		t.Fatalf("successor unlinked: %v", err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("successor identity changed")
	}
	_ = successor.Close()
}

func TestLocalDataSocketLeasePinsParentDuringStaleRecovery(t *testing.T) {
	root, err := os.MkdirTemp(privateSocketTempRoot(t), "sr-parent-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	parent := filepath.Join(root, "private")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(parent, "data.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := os.Chmod(socket, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = stale.Close()
	lease, err := acquireLocalDataSocketLease(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	oldParent := parent + ".old"
	if err := os.Rename(parent, oldParent); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	successor, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	successor.SetUnlinkOnClose(false)
	if err := os.Chmod(socket, 0o600); err != nil {
		t.Fatal(err)
	}
	defer successor.Close()
	if err := lease.removeStaleSocket(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(oldParent, "data.sock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pinned stale socket remains: %v", err)
	}
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("replacement-parent socket was touched: %v", err)
	}
}

func TestOpenPrivateLocalDataListenerRejectsSymlinkPath(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "data.sock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := openPrivateLocalDataListener(link); err == nil {
		t.Fatal("symlink local-data socket path was accepted")
	}
	body, err := os.ReadFile(target)
	if err != nil || string(body) != "keep" {
		t.Fatalf("symlink target changed: body=%q err=%v", body, err)
	}
}

func TestPrivateLocalDataListenerFailureIsFatal(t *testing.T) {
	extraErr := make(chan error, 1)
	extraErr <- errors.New("injected local listener failure")
	server := &http.Server{Addr: "127.0.0.1:0", Handler: http.NotFoundHandler()}
	err := listenAndServeWithSignalsExtra(server, nil, time.Second, nil, extraErr)
	if err == nil || !strings.Contains(err.Error(), "injected local listener failure") {
		t.Fatalf("listener failure = %v, want fatal propagation", err)
	}
}
