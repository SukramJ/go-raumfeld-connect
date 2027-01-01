// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

// Package spotify runs librespot as a Spotify Connect receiver and exposes
// the PCM it writes to stdout as a stream.Source.
//
// Measured with librespot 0.8.0 (pipe backend) on 2026-12-19: stdout is
// S16 at 176400 B/s of track time; librespot decodes as fast as it is
// read, so stdout is read at playback pace (stream.Paced). While paused it
// writes nothing, and stdout stayed open across the disconnect of a
// session that had not played.
// Its software volume scales the samples linearly, also with
// --volume-ctrl fixed; Receiver undoes that so the zone gets full scale
// and the zone's own volume follows the app.
package spotify

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/SukramJ/go-raumfeld-connect/internal/stream"
)

// Config describes one receiver.
type Config struct {
	Bin  string // librespot binary
	Name string // Spotify Connect device name

	// Buffer bounds the audio held between librespot and the renderer.
	Buffer time.Duration

	// Hook, if set, is the executable librespot's --onevent runs, with
	// "-spotify-hook" and the socket path; it must call SendEvent.
	Hook string
	// ActiveTimeout is how long after play ends — paused, stopped or
	// disconnected — the session stays active.
	ActiveTimeout time.Duration
}

// EventKind names a session change.
type EventKind string

// Session changes.
const (
	Active   EventKind = "active"   // audio began, the session is active
	Inactive EventKind = "inactive" // ActiveTimeout passed after play ended
	Volume   EventKind = "volume"   // the app changed the volume
	Paused   EventKind = "paused"   // the app paused an active session
	Resumed  EventKind = "resumed"  // a paused session plays again
)

// Event is one session change.
type Event struct {
	Kind   EventKind
	Volume int // for Volume: librespot's VOLUME, 0..65535
}

// MaxVolume is librespot's full volume (VOLUME on volume_changed, measured
// range 0..65535).
const MaxVolume = 65535

// Receiver is a running librespot instance.
type Receiver struct {
	Source *stream.Live
	// Events carries the session changes when Config.Hook is set.
	Events <-chan Event

	gain *gain
	ln   net.Listener // hook socket, nil without Config.Hook
	cmd  *exec.Cmd
	ctx  context.Context // Start's: once it is cancelled, the end is wanted
	dir  string
	done chan struct{} // closed when stderr is drained
}

// Start launches librespot; it stops when ctx is cancelled.
func Start(ctx context.Context, c Config, log *slog.Logger) (*Receiver, error) {
	dir, err := os.MkdirTemp("", "raumfeld-spotify-")
	if err != nil {
		return nil, err
	}
	fail := func(ln net.Listener, err error) (*Receiver, error) {
		if ln != nil {
			_ = ln.Close()
		}
		_ = os.RemoveAll(dir)
		return nil, err
	}

	// The flags of the measured runs (2026-12-19): pipe backend in S16,
	// sink events, no audio or credential cache. Zeroconf picks its port.
	args := []string{"-n", c.Name, "-B", "pipe", "-f", "S16", "-E", "fixed", "-G", "-H"}
	g := &gain{}
	g.volume.Store(MaxVolume)
	var (
		events chan Event
		ln     net.Listener
	)
	if c.Hook != "" {
		sock := filepath.Join(dir, "hook.sock")
		var lc net.ListenConfig
		if ln, err = lc.Listen(ctx, "unix", sock); err != nil {
			return fail(nil, err)
		}
		// librespot passes the event in the environment; a script fixes
		// the arguments, whatever way librespot starts the program.
		script := filepath.Join(dir, "hook.sh")
		body := "#!/bin/sh\nexec " + shellQuote(c.Hook) + " -spotify-hook " + shellQuote(sock) + "\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil { //nolint:gosec // the script must be executable; dir is private (0700)
			return fail(ln, err)
		}
		args = append(args, "-Q", "--onevent", script)
		events = make(chan Event, 16)
		raw := make(chan rawEvent, 16)
		go acceptEvents(ctx, ln, raw, log)
		go session(ctx, raw, events, g, c.ActiveTimeout, log)
	}

	cmd := exec.CommandContext(ctx, c.Bin, args...) //nolint:gosec // the binary and its arguments come from the operator's flags
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fail(ln, err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fail(ln, err)
	}
	if err := cmd.Start(); err != nil {
		return fail(ln, fmt.Errorf("start %s: %w", c.Bin, err))
	}
	log.Info("spotify.started", slog.String("name", c.Name), slog.Int("pid", cmd.Process.Pid))

	g.r = stream.NewPaced(stdout, stream.CD)
	r := &Receiver{
		Source: stream.NewLive(g, stream.CD, c.Buffer),
		Events: events,
		gain:   g,
		ln:     ln,
		cmd:    cmd,
		ctx:    ctx,
		dir:    dir,
		done:   make(chan struct{}),
	}
	go r.logStderr(stderr, log.With(slog.String("name", c.Name)))
	return r, nil
}

// Wait waits for librespot to exit and removes its files. It
// returns nil only for an end that Start's ctx asked for.
func (r *Receiver) Wait() error {
	<-r.done
	err := r.cmd.Wait()
	if r.ln != nil {
		_ = r.ln.Close()
	}
	_ = os.RemoveAll(r.dir)
	var ee *exec.ExitError
	switch {
	case r.ctx.Err() == nil && err == nil:
		return errors.New("librespot ended by itself")
	case r.ctx.Err() == nil:
		return fmt.Errorf("librespot ended by itself: %w", err)
	case errors.Is(err, context.Canceled) || errors.As(err, &ee) && !ee.Exited():
		return nil // stopped by the SIGTERM from ctx
	}
	return err
}

// logStderr forwards librespot's log: warnings and errors at Warn, the
// rest at Debug.
func (r *Receiver) logStderr(stderr io.Reader, log *slog.Logger) {
	defer close(r.done)
	br := bufio.NewReaderSize(stderr, 64<<10)
	for {
		// A longer line comes in pieces. Reading must go on to the end: the
		// process blocks once the pipe is full.
		b, _, err := br.ReadLine()
		if err != nil {
			return
		}
		line := string(b)
		if strings.Contains(line, " WARN ") || strings.Contains(line, " ERROR ") {
			log.Warn("spotify.log", slog.String("msg", line))
		} else {
			log.Debug("spotify.log", slog.String("msg", line))
		}
	}
}

// shellQuote quotes s for /bin/sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// rawEvent is one hook call as it bears on the zone.
type rawEvent struct {
	kind   EventKind // Active: audio runs; Inactive: audio stopped; Paused; Volume
	volume int
}

// hookLine maps librespot's --onevent environment to the line sent to the
// daemon, "" for events the bridge does not use. Measured events
// (2026-12-19): "sink" with SINK_STATUS running when audio starts and
// closed on every pause, at the end of the queue and on disconnect; "playing" and "paused"; "stopped" at the end of
// the queue and after "session_disconnected"; "volume_changed" with VOLUME.
func hookLine(env func(string) string) (string, error) {
	switch ev := env("PLAYER_EVENT"); ev {
	case "playing":
		return string(Active), nil
	case "paused":
		return string(Paused), nil
	case "stopped", "session_disconnected":
		return string(Inactive), nil
	case "sink":
		switch st := env("SINK_STATUS"); st {
		case "running":
			return string(Active), nil
		case "closed":
			return string(Inactive), nil
		default:
			return "", nil
		}
	case "volume_changed":
		v := env("VOLUME")
		if _, err := parseVolume(v); err != nil {
			return "", err
		}
		return string(Volume) + " " + v, nil
	case "":
		return "", errors.New("PLAYER_EVENT not set")
	default:
		return "", nil
	}
}

func parseVolume(s string) (int, error) {
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 || v > MaxVolume {
		return 0, fmt.Errorf("volume %q: want 0..%d", s, MaxVolume)
	}
	return v, nil
}

func parseEvent(line string) (rawEvent, error) {
	f := strings.Fields(line)
	switch {
	case len(f) == 1 && (f[0] == string(Active) || f[0] == string(Inactive) || f[0] == string(Paused)):
		return rawEvent{kind: EventKind(f[0])}, nil
	case len(f) == 2 && f[0] == string(Volume):
		v, err := parseVolume(f[1])
		if err != nil {
			return rawEvent{}, err
		}
		return rawEvent{kind: Volume, volume: v}, nil
	}
	return rawEvent{}, fmt.Errorf("hook event %q", line)
}

// SendEvent is the hook side: it reads the event from env (os.Getenv when
// librespot runs the hook) and passes it to the daemon's socket.
func SendEvent(ctx context.Context, sock string, env func(string) string) error {
	line, err := hookLine(env)
	if err != nil || line == "" {
		return err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_, err = io.WriteString(conn, line+"\n")
	return err
}

// acceptPause lies between a failed Accept and the next one.
const acceptPause = time.Second

// acceptEvents reads one event per hook connection into raw.
func acceptEvents(ctx context.Context, ln net.Listener, raw chan<- rawEvent, log *slog.Logger) {
	for {
		conn, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // out of descriptors, for one: that may pass
			log.Warn("spotify.hook", slog.String("err", err.Error()))
			select {
			case <-ctx.Done():
				return
			case <-time.After(acceptPause):
			}
			continue
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		line, err := bufio.NewReader(conn).ReadString('\n')
		_ = conn.Close()
		ev, perr := parseEvent(line)
		if err != nil || perr != nil {
			log.Warn("spotify.hook", slog.Any("err", errors.Join(err, perr)))
			continue
		}
		log.Debug("spotify.event", slog.String("kind", string(ev.kind)), slog.Int("volume", ev.volume))
		select {
		case raw <- ev:
		case <-ctx.Done():
			return
		}
	}
}

// drainTime is meant to exceed the audio left in the pipe when librespot
// pauses: 64 KiB, Linux's default pipe size, are 0.37 s.
const drainTime = time.Second

// session turns hook calls into session changes: Active when audio runs,
// Inactive once it has not run for timeout. A pause, a disconnect and the
// end of the queue all start that timer; the zone is kept through short
// pauses. An active session that has written no audio for timeout ends
// too: unpaced, a run ended in a loop of unplayable tracks after "playing"
// with no bytes and no pause or stop event (2026-12-19). Volumes also set
// the gain that undoes librespot's attenuation.
//
// Only "paused" gives Paused. The end of the queue closes the sink and
// stops without it, and the audio still buffered then must play out.
func session(ctx context.Context, raw <-chan rawEvent, events chan<- Event, g *gain, timeout time.Duration, log *slog.Logger) {
	var (
		active      bool
		paused      bool
		pausedAt    time.Time
		activeSince time.Time
		starvedAt   time.Time // the session ended for lack of audio, and no hook call came since
		idle        <-chan time.Time
		timer       *time.Timer
	)
	starve := time.NewTicker(max(min(timeout/2, time.Second), 10*time.Millisecond))
	defer starve.Stop()
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer, idle = nil, nil
		}
	}
	emit := func(ev Event) bool {
		select {
		case events <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for {
		select {
		case <-ctx.Done():
			stopTimer()
			return
		case <-starve.C:
			last := g.lastData()
			// Audio that keeps coming after the pipe has drained means the
			// session is not paused (hook calls can overlap).
			if paused && last.Sub(pausedAt) > drainTime {
				stopTimer()
				paused = false
				if !emit(Event{Kind: Resumed}) {
					return
				}
			}
			if last.Before(activeSince) {
				last = activeSince
			}
			if active && timer == nil && time.Since(last) > timeout {
				log.Info("spotify.no_audio", slog.Duration("for", time.Since(last).Round(time.Second)))
				active, starvedAt = false, time.Now()
				if !emit(Event{Kind: Inactive}) {
					return
				}
			}
			if !active && !starvedAt.IsZero() && last.After(starvedAt) {
				log.Info("spotify.audio_again")
				active, activeSince, starvedAt = true, time.Now(), time.Time{}
				if !emit(Event{Kind: Active}) {
					return
				}
			}
		case <-idle:
			// Hook calls can overlap (2026-12-19); a late "paused" after
			// a resume is not measured, this check is a precaution: audio
			// still flowing keeps the session.
			if since := time.Since(g.lastData()); since < timeout {
				timer.Reset(timeout - since)
				continue
			}
			timer, idle = nil, nil
			active, paused = false, false
			if !emit(Event{Kind: Inactive}) {
				return
			}
		case ev := <-raw:
			if ev.kind != Volume {
				starvedAt = time.Time{}
			}
			switch ev.kind {
			case Active:
				stopTimer()
				kind := Active
				switch {
				case paused:
					kind = Resumed
				case active:
					continue
				}
				active, paused, activeSince = true, false, time.Now()
				if !emit(Event{Kind: kind}) {
					return
				}
			case Inactive, Paused:
				if active && timer == nil {
					timer = time.NewTimer(timeout)
					idle = timer.C
				}
				if ev.kind == Paused && active && !paused {
					paused, pausedAt = true, time.Now()
					if !emit(Event{Kind: Paused}) {
						return
					}
				}
			case Volume:
				g.volume.Store(int32(ev.volume)) //nolint:gosec // parseVolume bounds it to 0..65535
				log.Debug("spotify.gain", slog.Int("volume", ev.volume))
				if !emit(Event{Kind: Volume, Volume: ev.volume}) {
					return
				}
			case Resumed: // derived here, no hook sends it
			}
		}
	}
}

// ZoneVolume maps librespot's volume, 0..65535, linearly onto 0..maxVol.
// How VOLUME relates to the app's slider is not measured, nor how
// Raumfeld's 0..100 scale relates to loudness.
func ZoneVolume(v, maxVol int) int {
	v = min(max(v, 0), MaxVolume)
	return (v*maxVol + MaxVolume/2) / MaxVolume
}
