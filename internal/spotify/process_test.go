// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package spotify

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func startScript(ctx context.Context, t *testing.T, body string) *Receiver {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake librespot is a shell script")
	}
	bin := filepath.Join(t.TempDir(), "librespot")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	r, err := Start(ctx, Config{Bin: bin, Name: "Test Room", Buffer: time.Second}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// waitFor returns Wait's result, or fails when it does not return.
func waitFor(t *testing.T, r *Receiver) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- r.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		_ = r.cmd.Process.Kill()
		t.Fatal("Wait does not return")
		return nil
	}
}

func TestWaitReportsAnEndNobodyAskedFor(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"signal": "kill -SEGV $$\nsleep 30\n",
		"exit 0": "exit 0\n",
		"exit 1": "exit 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := waitFor(t, startScript(t.Context(), t, body)); err == nil {
				t.Error("Wait = nil, want an error: ctx is still running")
			}
		})
	}
}

func TestWaitAfterCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := startScript(ctx, t, "exec sleep 30\n")
	cancel()
	if err := waitFor(t, r); err != nil {
		t.Errorf("Wait = %v, want nil", err)
	}
}

func TestLongLogLineDoesNotBlockTheProcess(t *testing.T) {
	t.Parallel()
	r := startScript(t.Context(), t, `head -c 100000 /dev/zero | tr '\0' x >&2
i=0; while [ $i -lt 40 ]; do echo; head -c 9000 /dev/zero | tr '\0' y; i=$((i+1)); done >&2
exit 7
`)
	if err := waitFor(t, r); err == nil {
		t.Error("Wait = nil, want exit status 7")
	}
}

// flakyListener fails once the way a process out of descriptors does.
type flakyListener struct {
	net.Listener
	failed bool
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if !l.failed {
		l.failed = true
		return nil, &net.OpError{Op: "accept", Err: syscall.EMFILE}
	}
	return l.Listener.Accept()
}

func TestHookSurvivesAFailedAccept(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "h")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "h.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip("unix sockets unavailable:", err)
	}
	events := make(chan rawEvent, 1)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		acceptEvents(t.Context(), &flakyListener{Listener: ln}, events, slog.New(slog.DiscardHandler))
	}()
	if err := SendEvent(t.Context(), sock, func(k string) string { return map[string]string{"PLAYER_EVENT": "playing"}[k] }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-events:
	case <-time.After(5 * time.Second):
		t.Error("the event after the failure did not arrive")
	}
	_ = ln.Close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the loop goes on after the listener was closed")
	}
}
