// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package spotify

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestMain lets the test binary act as the hook librespot runs.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "-spotify-hook" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := SendEvent(ctx, os.Args[2], os.Getenv)
		cancel()
		if err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeLibrespot checks the flags of the measured runs, runs the --onevent
// program as librespot does — event in the environment — and writes the
// PCM next to it: S16 attenuated to volume 32767.
const fakeLibrespot = `#!/bin/sh
hook=""
while [ $# -gt 0 ]; do
	case "$1" in
	--onevent) hook="$2"; shift ;;
	-B) [ "$2" = pipe ] || exit 3; shift ;;
	-f) [ "$2" = S16 ] || exit 4; shift ;;
	esac
	shift
done
[ -n "$hook" ] || exit 2
PLAYER_EVENT=volume_changed VOLUME=32767 "$hook"
PLAYER_EVENT=sink SINK_STATUS=running "$hook"
cat "$0.pcm"
exec sleep 30
`

func TestStartEndToEnd(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the fake librespot is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "librespot")
	if err := os.WriteFile(bin, []byte(fakeLibrespot), 0o700); err != nil { //nolint:gosec // the fake must be executable
		t.Fatal(err)
	}
	// 200 ms of frames, every sample 1000 (attenuated from 2000).
	if err := os.WriteFile(bin+".pcm", bytes.Repeat(s16(1000, 1000), 2*4410), 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, err := Start(ctx, Config{Bin: bin, Name: "Test Room", Buffer: time.Second, Hook: exe, ActiveTimeout: time.Second},
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []Event{{Kind: Volume, Volume: 32767}, {Kind: Active}} {
		select {
		case got := <-r.Events:
			if got != want {
				t.Fatalf("event = %+v, want %+v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no event, want %+v", want)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for r.Source.Stats().In < 4*4410*2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	p := make([]byte, 4)
	if _, err := r.Source.Read(p); err != nil {
		t.Fatal(err)
	}
	if got := int16(binary.LittleEndian.Uint16(p)); got != 2000 { //nolint:gosec // two's complement on purpose
		t.Errorf("first sample = %d, want 2000 (attenuation undone)", got)
	}
	cancel()
	if err := r.Wait(); err != nil {
		t.Errorf("Wait = %v", err)
	}
}
