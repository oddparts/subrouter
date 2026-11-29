//go:build linux

package main

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestTakeoverTCPListenerKeepsTheSameKernelSocketAccepting(t *testing.T) {
	original, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcp, ok := original.(*net.TCPListener)
	if !ok {
		original.Close()
		t.Fatal("listener is not TCP")
	}
	file, err := tcp.File()
	if err != nil {
		original.Close()
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = original.Close(); _ = file.Close() })
	requirePidfdGetfd(t, file)

	taken, err := takeoverTCPListener(os.Getpid(), int(file.Fd()), original.Addr().String())
	if err != nil {
		t.Fatalf("take over listener: %v", err)
	}
	t.Cleanup(func() { _ = taken.Close() })
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	accepted := make(chan error, 1)
	go func() {
		connection, acceptErr := taken.Accept()
		if acceptErr != nil {
			accepted <- acceptErr
			return
		}
		defer connection.Close()
		buffer := make([]byte, 4)
		_, acceptErr = io.ReadFull(connection, buffer)
		if acceptErr == nil && string(buffer) != "ping" {
			acceptErr = io.ErrUnexpectedEOF
		}
		accepted <- acceptErr
	}()

	client, err := net.DialTimeout("tcp", taken.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write([]byte("ping")); err != nil {
		client.Close()
		t.Fatal(err)
	}
	_ = client.Close()
	select {
	case err := <-accepted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("inherited listener stopped accepting after the original owner closed")
	}
}

// Probe a known descriptor so a sandbox restriction cannot mask a takeover bug.
func requirePidfdGetfd(t *testing.T, file *os.File) {
	t.Helper()
	pidfd, err := unix.PidfdOpen(os.Getpid(), 0)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		t.Skipf("pidfd_open unavailable: %v", err)
	}
	if err != nil {
		t.Fatalf("probe pidfd_open: %v", err)
	}
	defer unix.Close(pidfd)

	fd, err := unix.PidfdGetfd(pidfd, int(file.Fd()), 0)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		t.Skipf("pidfd_getfd unavailable: %v", err)
	}
	if err != nil {
		t.Fatalf("probe pidfd_getfd: %v", err)
	}
	unix.Close(fd)
}
