// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package spotify

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestHookLine(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		env     map[string]string
		want    string
		wantErr bool
	}{
		{map[string]string{"PLAYER_EVENT": "playing", "POSITION_MS": "3025"}, "active", false},
		{map[string]string{"PLAYER_EVENT": "sink", "SINK_STATUS": "running"}, "active", false},
		{map[string]string{"PLAYER_EVENT": "sink", "SINK_STATUS": "closed"}, "inactive", false},
		{map[string]string{"PLAYER_EVENT": "paused"}, "paused", false},
		{map[string]string{"PLAYER_EVENT": "stopped"}, "inactive", false},
		{map[string]string{"PLAYER_EVENT": "session_disconnected"}, "inactive", false},
		{map[string]string{"PLAYER_EVENT": "volume_changed", "VOLUME": "32767"}, "volume 32767", false},
		{map[string]string{"PLAYER_EVENT": "track_changed"}, "", false},
		{map[string]string{"PLAYER_EVENT": "volume_changed", "VOLUME": "70000"}, "", true},
		{map[string]string{}, "", true},
	} {
		got, err := hookLine(env(c.env))
		if got != c.want || (err != nil) != c.wantErr {
			t.Errorf("hookLine(%v) = %q, %v; want %q, err %v", c.env, got, err, c.want, c.wantErr)
		}
	}
}

func TestZoneVolume(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ in, max, want int }{
		{0, 100, 0}, {32767, 100, 50}, {65535, 100, 100}, {65535, 40, 40}, {12287, 100, 19}, {-1, 100, 0},
	} {
		if got := ZoneVolume(c.in, c.max); got != c.want {
			t.Errorf("ZoneVolume(%d, %d) = %d, want %d", c.in, c.max, got, c.want)
		}
	}
}

func s16(samples ...int16) []byte {
	b := make([]byte, 2*len(samples))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(s)) //nolint:gosec // two's complement on purpose
	}
	return b
}

func TestGainRestoresFullScale(t *testing.T) {
	t.Parallel()
	// Measured pair (2026-12-19, --volume-ctrl fixed): VOLUME 32767 gave
	// peak 16385; samples scaled by V/65535.
	for _, c := range []struct {
		volume int32
		in     []int16
		want   []int16
	}{
		{32767, []int16{1000, -1000, 0}, []int16{2000, -2000, 0}},
		{65535, []int16{1000, -1000}, []int16{1000, -1000}},
		{0, []int16{1, -1}, []int16{1, -1}},
		// The guard: a chunk still at the old volume is not clipped, it
		// is amplified at most to full scale.
		{12287, []int16{20000, -10000}, []int16{32767, -16384}},
	} {
		g := &gain{r: bytes.NewReader(s16(c.in...))}
		g.volume.Store(c.volume)
		p := make([]byte, 64)
		n, _ := g.Read(p)
		if got, want := p[:n], s16(c.want...); !bytes.Equal(got, want) {
			t.Errorf("volume %d: %v → % x, want % x", c.volume, c.in, got, want)
		}
	}
}

func TestGainCarriesSplitSample(t *testing.T) {
	t.Parallel()
	data := s16(1000, 2000)
	g := &gain{r: &chunked{data: data, sizes: []int{3, 1}}}
	g.volume.Store(32767)
	var out []byte
	p := make([]byte, 16)
	for range 3 {
		n, err := g.Read(p)
		out = append(out, p[:n]...)
		if err != nil {
			break
		}
	}
	if want := s16(2000, 4000); !bytes.Equal(out, want) {
		t.Errorf("out = % x, want % x", out, want)
	}
}

// chunked returns data in reads of the given sizes.
type chunked struct {
	data  []byte
	sizes []int
}

func (c *chunked) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := len(c.data)
	if len(c.sizes) > 0 {
		n, c.sizes = min(n, c.sizes[0]), c.sizes[1:]
	}
	n = copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}

func TestSessionIdleAndVolume(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	raw := make(chan rawEvent)
	events := make(chan Event, 4)
	g := &gain{}
	go session(ctx, raw, events, g, 50*time.Millisecond, slog.New(slog.DiscardHandler))

	expect := func(want Event) {
		t.Helper()
		select {
		case got := <-events:
			if got != want {
				t.Fatalf("event = %+v, want %+v", got, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("no event, want %+v", want)
		}
	}
	raw <- rawEvent{kind: Inactive} // "paused" at session start: nothing
	raw <- rawEvent{kind: Volume, volume: 32767}
	expect(Event{Kind: Volume, Volume: 32767})
	if v := g.volume.Load(); v != 32767 {
		t.Errorf("gain volume = %d, want 32767", v)
	}
	// Audio flows while the session is meant to stay active.
	flowing, stopFlow := context.WithCancel(ctx)
	go func() {
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			g.touch(time.Now())
			select {
			case <-flowing.Done():
				return
			case <-tick.C:
			}
		}
	}()
	raw <- rawEvent{kind: Active}
	expect(Event{Kind: Active})
	raw <- rawEvent{kind: Active} // "sink running" with "playing": once
	raw <- rawEvent{kind: Inactive}
	raw <- rawEvent{kind: Active} // resumed within the timeout: kept
	select {
	case ev := <-events:
		t.Fatalf("event %+v during a short pause", ev)
	case <-time.After(100 * time.Millisecond):
	}
	stopFlow()
	raw <- rawEvent{kind: Inactive}
	expect(Event{Kind: Inactive})
}

func TestSessionKeptWhileAudioFlows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	raw := make(chan rawEvent)
	events := make(chan Event, 4)
	g := &gain{}
	go session(ctx, raw, events, g, 50*time.Millisecond, slog.New(slog.DiscardHandler))
	raw <- rawEvent{kind: Active}
	<-events
	raw <- rawEvent{kind: Inactive} // a late "paused" while audio still runs
	stop := time.After(150 * time.Millisecond)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for done := false; !done; {
		select {
		case <-tick.C:
			g.touch(time.Now())
		case ev := <-events:
			t.Fatalf("event %+v while audio flows", ev)
		case <-stop:
			done = true
		}
	}
	select {
	case ev := <-events:
		if ev.Kind != Inactive {
			t.Fatalf("event %+v, want inactive", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no inactive after audio stopped")
	}
}

func TestHookRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sock := filepath.Join(t.TempDir(), "h.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", sock)
	if err != nil {
		t.Skip("unix sockets unavailable:", err)
	}
	defer func() { _ = ln.Close() }()
	raw := make(chan rawEvent, 1)
	go acceptEvents(ctx, ln, raw, slog.New(slog.DiscardHandler))
	for _, c := range []struct {
		env  map[string]string
		want rawEvent
	}{
		{map[string]string{"PLAYER_EVENT": "playing"}, rawEvent{kind: Active}},
		{map[string]string{"PLAYER_EVENT": "volume_changed", "VOLUME": "65535"}, rawEvent{kind: Volume, volume: 65535}},
		{map[string]string{"PLAYER_EVENT": "session_disconnected"}, rawEvent{kind: Inactive}},
	} {
		if err := SendEvent(ctx, sock, env(c.env)); err != nil {
			t.Fatal(err)
		}
		if got := <-raw; got != c.want {
			t.Fatalf("%v: event = %+v, want %+v", c.env, got, c.want)
		}
	}
	// Unused events send nothing and are no error.
	if err := SendEvent(ctx, sock, env(map[string]string{"PLAYER_EVENT": "track_changed"})); err != nil {
		t.Fatal(err)
	}
}

func TestShellQuote(t *testing.T) {
	t.Parallel()
	if got, want := shellQuote(`/opt/a b/it's`), `'/opt/a b/it'\''s'`; got != want {
		t.Errorf("shellQuote = %s, want %s", got, want)
	}
}

func TestSessionEndsWithoutAudio(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	raw := make(chan rawEvent)
	events := make(chan Event, 4)
	g := &gain{}
	go session(ctx, raw, events, g, 50*time.Millisecond, slog.New(slog.DiscardHandler))
	raw <- rawEvent{kind: Active} // "playing", then no bytes and no pause
	if ev := <-events; ev.Kind != Active {
		t.Fatalf("event %+v, want active", ev)
	}
	select {
	case ev := <-events:
		if ev.Kind != Inactive {
			t.Fatalf("event %+v, want inactive", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("session kept without audio")
	}
}

func TestSessionPause(t *testing.T) {
	t.Parallel()
	raw := make(chan rawEvent)
	events := make(chan Event, 4)
	g := &gain{}
	go session(t.Context(), raw, events, g, 3*time.Second, slog.New(slog.DiscardHandler))
	expect := func(want EventKind) {
		t.Helper()
		select {
		case got := <-events:
			if got.Kind != want {
				t.Fatalf("event = %s, want %s", got.Kind, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no event, want %s", want)
		}
	}
	raw <- rawEvent{kind: Paused} // session arrives paused: nothing to pause
	raw <- rawEvent{kind: Active}
	expect(Active)
	raw <- rawEvent{kind: Inactive} // "sink closed"
	raw <- rawEvent{kind: Paused}
	expect(Paused)
	raw <- rawEvent{kind: Active} // "sink running"
	raw <- rawEvent{kind: Active} // "playing"
	expect(Resumed)
	raw <- rawEvent{kind: Inactive} // end of the queue: no Paused
	expect(Inactive)

	raw <- rawEvent{kind: Active}
	expect(Active)
	raw <- rawEvent{kind: Paused}
	expect(Paused)
	g.touch(time.Now().Add(2 * drainTime)) // audio keeps coming
	expect(Resumed)
}

// Audio that comes back after the session ended for lack of it, as after an
// outage of the Internet connection, starts it again; no hook call says so.
func TestSessionReturnsWithTheAudio(t *testing.T) {
	t.Parallel()
	raw := make(chan rawEvent)
	events := make(chan Event, 4)
	g := &gain{}
	go session(t.Context(), raw, events, g, 200*time.Millisecond, slog.New(slog.DiscardHandler))
	expect := func(want EventKind) {
		t.Helper()
		select {
		case got := <-events:
			if got.Kind != want {
				t.Fatalf("event = %s, want %s", got.Kind, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no event, want %s", want)
		}
	}
	raw <- rawEvent{kind: Active}
	expect(Active)
	expect(Inactive) // no audio
	g.touch(time.Now())
	expect(Active)
	// After a stop the rest in the pipe does not count.
	expect(Inactive)
	raw <- rawEvent{kind: Inactive}
	g.touch(time.Now())
	select {
	case ev := <-events:
		t.Fatalf("event %s after a stop", ev.Kind)
	case <-time.After(500 * time.Millisecond):
	}
}

// Idle time is measured with the monotonic clock.
func TestLastDataIsMonotonic(t *testing.T) {
	t.Parallel()
	g := &gain{r: bytes.NewReader(make([]byte, 4))}
	if _, err := g.Read(make([]byte, 4)); err != nil {
		t.Fatal(err)
	}
	if at := g.lastData(); !strings.Contains(at.String(), " m=") || time.Since(at) > time.Minute {
		t.Errorf("last data %v, want a monotonic reading of now", at)
	}
}
