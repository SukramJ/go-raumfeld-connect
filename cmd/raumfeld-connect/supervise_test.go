// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SukramJ/go-raumfeld-connect/internal/airplay"
)

// logBuffer collects the log of a run.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startBridges runs AirPlay receivers for rooms with a shell script in
// place of shairport-sync; $4 is the room.
func startBridges(ctx context.Context, t *testing.T, script string, rooms ...string) (dir string, log *logBuffer, result <-chan error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake shairport-sync is a shell script")
	}
	dir = t.TempDir()
	bin := filepath.Join(dir, "shairport-sync")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncd "+dir+"\necho x >> \"runs-$4\"\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	log = &logBuffer{}
	res := make(chan error, 1)
	go func() {
		res <- runBridges(ctx, slog.New(slog.NewTextHandler(log, nil)), bridgeConfig{
			airplayRooms: rooms,
			airplay:      airplay.Config{Bin: bin, Port: 7000, Buffer: time.Second},
			maxVolume:    100,
		}, playOptions{host: "127.0.0.1", port: freePort(t), volume: -1})
	}()
	return dir, log, res
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Error(err)
		return 0
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

func result(t *testing.T, res <-chan error) error {
	t.Helper()
	select {
	case err := <-res:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("runBridges does not return")
		return nil
	}
}

func TestLastReceiverGoneIsAnError(t *testing.T) {
	t.Parallel()
	_, log, res := startBridges(t.Context(), t, "kill -SEGV $$\nsleep 30\n", "Bad")
	if err := result(t, res); err == nil || !strings.Contains(err.Error(), "Bad") {
		t.Errorf("runBridges = %v, want an error that names the room", err)
	}
	if out := log.String(); !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "room=Bad") {
		t.Errorf("no error for the room in the log:\n%s", out)
	}
}

func TestReceiverIsStartedAgainWhileOthersRun(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir, log, res := startBridges(ctx, t, `[ "$4" = Bad ] && [ ! -e died ] && touch died && kill -SEGV $$
exec sleep 30
`, "Bad", "Flur")
	runs := func(room string) int {
		b, _ := os.ReadFile(filepath.Join(dir, "runs-"+room))
		return strings.Count(string(b), "x")
	}
	eventually(t, func() string {
		if n := runs("Bad"); n != 2 {
			return fmt.Sprintf("Bad was started %d times, want 2; log:\n%s", n, log)
		}
		return ""
	})
	if n := runs("Flur"); n != 1 {
		t.Errorf("Flur was started %d times, want 1", n)
	}
	cancel()
	if err := result(t, res); err != nil {
		t.Errorf("runBridges = %v after the end was asked for, want nil", err)
	}
}
