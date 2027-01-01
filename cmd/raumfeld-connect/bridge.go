// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SukramJ/go-raumfeld-connect/internal/airplay"
	"github.com/SukramJ/go-raumfeld-connect/internal/announce"
	"github.com/SukramJ/go-raumfeld-connect/internal/host"
	"github.com/SukramJ/go-raumfeld-connect/internal/spotify"
	"github.com/SukramJ/go-raumfeld-connect/internal/stream"
	"github.com/SukramJ/go-raumfeld-connect/internal/upnp"
	"github.com/SukramJ/go-raumfeld-connect/internal/zone"
)

// receiver is one room's audio source with its session changes, AirPlay
// or Spotify alike.
type receiver struct {
	kind   string // log prefix: "airplay" or "spotify"
	room   string
	source *stream.Live
	events <-chan sessionEvent
	wait   func() error
}

type sessionKind int

const (
	sessionActive sessionKind = iota
	sessionInactive
	sessionVolume
	sessionPaused
	sessionResumed
)

// sessionEvent is a session change; zoneVolume is set for sessionVolume.
type sessionEvent struct {
	kind       sessionKind
	zoneVolume int
}

// bridgeConfig is what runBridges starts.
type bridgeConfig struct {
	airplayRooms []string
	airplay      airplay.Config
	spotifyRooms []string
	spotify      spotify.Config
	maxVolume    int
	stateDir     string // keeps what rooms had before a session, "" = memory only
	announce     bool   // run the announcer of package announce
	avahi        string // avahi-publish binary
}

// runBridges runs one receiver per room and kind until ctx ends;
// the streams share one HTTP port under per-receiver paths. AirPlay
// receivers take consecutive RTSP ports from bc.airplay.Port. Each room's
// zone is taken over when its session becomes active and restored when it
// ends, so a zone is left alone while nobody plays to it. Receivers whose
// rooms share a zone, or that offer the same room, share it: the first
// session plays, the others wait until it is released. A receiver whose
// process ends or cannot be started is started again; when none is left
// running, runBridges returns an error.
func runBridges(ctx context.Context, log *slog.Logger, bc bridgeConfig, o playOptions) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	bc.airplay.Hook = strconv.Quote(exe) + " -airplay-hook"
	bc.spotify.Hook = exe
	mux := http.NewServeMux()
	stopServer, err := serve(ctx, log, o.port, mux)
	if err != nil {
		return err
	}
	defer stopServer()
	warnNativeSpotify(ctx, log, o.host, bc.spotifyRooms)

	owners := newZoneOwners()
	keep := newKeeper(ctx, log, o, owners, bc.stateDir)
	defer func() { stop(); keep.wait() }()
	var (
		wg   sync.WaitGroup
		errs []error
		mu   sync.Mutex
	)
	var up atomic.Int32 // receivers running; those not started yet count
	up.Store(int32(len(bc.airplayRooms) + len(bc.spotifyRooms)))
	run := func(kind, room, path string, start func(context.Context) (receiver, error)) {
		l := log.With(slog.String("room", room), slog.String("via", kind))
		ro := o
		ro.room, ro.path = room, path
		s := &supervised{
			log: l, kind: kind, room: room, start: start, up: &up,
			follow: func(ctx context.Context, rcv receiver) error { return runBridge(ctx, l, rcv, ro, owners, keep) },
		}
		inst, err := s.launch(ctx)
		mux.Handle(path, s)
		wg.Go(func() {
			if err := s.run(ctx, inst, err); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				stop()
			}
		})
	}
	if bc.announce {
		hc := &http.Client{Timeout: 5 * time.Second}
		c, err := host.New("http://"+net.JoinHostPort(o.host, strconv.Itoa(host.DefaultPort)), hc)
		if err != nil {
			return err
		}
		defer startAnnouncer(ctx, len(bc.airplayRooms)+len(bc.spotifyRooms) > 0, func(ctx context.Context) {
			announce.Run(ctx, announce.Config{
				Bin: bc.avahi, Interval: announceInterval,
				Speakers: speakerAddrs(c),
			}, log)
		})()
	}
	for i, room := range bc.airplayRooms {
		c := bc.airplay
		c.Name, c.Port = room, bc.airplay.Port+i
		run("airplay", room, fmt.Sprintf("/airplay/%d.wav", i), func(ctx context.Context) (receiver, error) {
			rcv, err := airplay.Start(ctx, c, log.With(slog.String("room", room)))
			if err != nil {
				return receiver{}, err
			}
			return airplayReceiver(ctx, room, rcv, bc.maxVolume), nil
		})
	}
	for i, room := range bc.spotifyRooms {
		c := bc.spotify
		c.Name = room
		run("spotify", room, fmt.Sprintf("/spotify/%d.wav", i), func(ctx context.Context) (receiver, error) {
			rcv, err := spotify.Start(ctx, c, log.With(slog.String("room", room)))
			if err != nil {
				return receiver{}, err
			}
			return spotifyReceiver(ctx, room, rcv, bc.maxVolume), nil
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// airplayReceiver adapts an AirPlay receiver's hook events.
func airplayReceiver(ctx context.Context, room string, rcv *airplay.Receiver, maxVolume int) receiver {
	ch := make(chan sessionEvent)
	merged := mergeVolumes(ctx, ch)
	go func() {
		for {
			var ev airplay.Event
			select {
			case <-ctx.Done():
				return
			case ev = <-rcv.Events:
			}
			var se sessionEvent
			switch ev.Kind {
			case airplay.Active:
				se = sessionEvent{kind: sessionActive}
			case airplay.Inactive:
				se = sessionEvent{kind: sessionInactive}
			case airplay.Volume:
				se = sessionEvent{kind: sessionVolume, zoneVolume: airplay.ZoneVolume(ev.Volume, maxVolume)}
			}
			select {
			case ch <- se:
			case <-ctx.Done():
				return
			}
		}
	}()
	return receiver{kind: "airplay", room: room, source: rcv.Source, events: merged, wait: rcv.Wait}
}

// spotifyReceiver adapts a Spotify receiver's session changes.
func spotifyReceiver(ctx context.Context, room string, rcv *spotify.Receiver, maxVolume int) receiver {
	ch := make(chan sessionEvent)
	merged := mergeVolumes(ctx, ch)
	go func() {
		for {
			var ev spotify.Event
			select {
			case <-ctx.Done():
				return
			case ev = <-rcv.Events:
			}
			var se sessionEvent
			switch ev.Kind {
			case spotify.Active:
				se = sessionEvent{kind: sessionActive}
			case spotify.Inactive:
				se = sessionEvent{kind: sessionInactive}
			case spotify.Paused:
				se = sessionEvent{kind: sessionPaused}
			case spotify.Resumed:
				se = sessionEvent{kind: sessionResumed}
			case spotify.Volume:
				se = sessionEvent{kind: sessionVolume, zoneVolume: spotify.ZoneVolume(ev.Volume, maxVolume)}
			}
			select {
			case ch <- se:
			case <-ctx.Done():
				return
			}
		}
	}()
	return receiver{kind: "spotify", room: room, source: rcv.Source, events: merged, wait: rcv.Wait}
}

// maxEvents bounds the session events that wait for a busy bridge.
const maxEvents = 64

// mergeVolumes passes events on. Of the volumes that wait for a bridge that
// is busy, with a speaker that does not answer for one, only the newest is
// kept: each costs a request, and the end of the session would wait for all.
func mergeVolumes(ctx context.Context, in <-chan sessionEvent) <-chan sessionEvent {
	out := make(chan sessionEvent)
	go func() {
		var q []sessionEvent
		for {
			var (
				next sessionEvent
				to   chan<- sessionEvent
				from = in
			)
			if len(q) > 0 {
				next, to = q[0], out
			}
			if len(q) >= maxEvents {
				from = nil
			}
			select {
			case <-ctx.Done():
				return
			case to <- next:
				q = q[1:]
			case ev := <-from:
				if ev.kind == sessionVolume {
					q = slices.DeleteFunc(q, func(e sessionEvent) bool { return e.kind == sessionVolume })
				}
				q = append(q, ev)
			}
		}
	}()
	return out
}

// runBridge follows one receiver's session events until ctx ends or the
// receiver's process exits.
func runBridge(ctx context.Context, log *slog.Logger, rcv receiver, o playOptions, owners *zoneOwners, keep *keeper) error {
	exited := make(chan error, 1)
	go func() { exited <- rcv.wait() }()
	b := &bridge{log: log, kind: rcv.kind, o: o, volume: o.volume, owners: owners, keep: keep}
	go logStats(ctx, log, rcv, b.playing.Load)
	look := time.NewTicker(o.retryPause())
	defer look.Stop()

	// When only this receiver ends, a waiting one gets the zone.
	defer func() { b.end(ctx, ctx.Err() != nil) }()
	for {
		select {
		case <-ctx.Done():
			b.end(ctx, true)
			return <-exited
		case err := <-exited:
			return err
		case <-b.freed:
			b.tryAgain(ctx)
		case <-b.retry:
			b.tryAgain(ctx)
		case <-look.C:
			b.look(ctx)
		case ev := <-rcv.events:
			switch ev.kind {
			case sessionActive:
				b.active, b.paused = true, false
				b.takeOver(ctx)
			case sessionInactive:
				b.active, b.paused = false, false
				b.end(ctx, false)
			case sessionVolume:
				b.setVolume(ctx, ev.zoneVolume)
			case sessionPaused:
				b.pause(ctx)
			case sessionResumed:
				b.resume(ctx)
			}
		}
	}
}

// bridge is the zone side of one receiver.
type bridge struct {
	log    *slog.Logger
	kind   string // log prefix
	o      playOptions
	volume int // zone volume to apply, -1 = leave unchanged
	owners *zoneOwners
	keep   *keeper
	active bool // the session is active
	paused bool // the active session is paused

	// Another takeover may succeed when one of these is ready: a zone was
	// freed while we wait for ours, or retryPause has passed.
	freed <-chan struct{}
	retry <-chan time.Time
	busy  string // zone and owner we wait for, "" if we do not
	last  string // error of the last takeover, to log it once

	t *target // nil while the zone is not ours
	// s is what the zone had before. Without t, it is what an outage left us:
	// the room is to be taken again.
	s       *saved
	away    bool        // the zone did not answer the last look
	idle    int         // looks in a row at a zone that is starting
	stopped bool        // stopped in the app
	playing atomic.Bool // t != nil, for the stats goroutine
}

// id names the receiver as a zone owner. A room can have two receivers.
func (b *bridge) id() string { return b.kind + " " + b.o.room }

func (b *bridge) tryAgain(ctx context.Context) {
	b.freed, b.retry = nil, nil
	if b.active && !b.paused && b.t == nil {
		b.takeOver(ctx)
	}
}

// failed logs why a takeover failed, once per reason, and lets it be tried
// again after a pause.
func (b *bridge) failed(ctx context.Context, err error) {
	level := slog.LevelDebug
	if msg := err.Error(); msg != b.last {
		b.last, level = msg, slog.LevelError
	}
	b.log.Log(ctx, level, b.kind+".zone", slog.String("err", err.Error()))
	b.retry = time.After(b.o.retryPause())
}

func (b *bridge) takeOver(ctx context.Context) {
	if b.t != nil {
		return
	}
	b.freed, b.retry = nil, nil
	t, err := resolve(ctx, b.log, b.o)
	if err != nil {
		b.failed(ctx, err)
		return
	}
	freed := b.owners.released() // before acquire, so that no release is missed
	owner, ho, ok := b.owners.acquire(t.zone.UDN, b.id())
	if !ok {
		b.owners.wait(t.zone.UDN, b.id())
		b.freed = freed
		b.retry = time.After(b.o.retryPause()) // the room can get another zone
		b.putBackOrphans(ctx, t.zone.UDN)
		if b.s != nil {
			b.keep.later(b.s) //nolint:contextcheck // outlives the session
			b.s = nil
		}
		if busy := t.zone.UDN + " " + owner; busy != b.busy {
			b.busy = busy
			b.log.Info(b.kind+".zone_busy", slog.String("zone", t.zone.UDN), slog.String("owner", owner))
		}
		return
	}
	waited := b.busy != ""
	b.busy = ""
	b.putBackOrphans(ctx, "") // of zones our room has left
	giveUp := func() {
		b.owners.release(t.zone.UDN, b.id())
		if t.formed != nil {
			unformZone(ctx, t.host, *t.formed, b.log)
		}
	}
	var s *saved
	if ho != nil {
		// Handed over by another receiver of this zone: keep the state saved
		// before the first takeover, which is what restore must put back.
		s = ho.s
		if ho.t.zone.Room.UDN == t.zone.Room.UDN {
			t.formed, t.woken = ho.t.formed, ho.t.woken // by the other receiver of our room
		}
		b.log.Info(b.kind+".zone_handed_over", slog.String("zone", t.zone.UDN))
	} else if s, err = b.original(ctx, t, waited); err != nil {
		giveUp()
		b.failed(ctx, err)
		return
	}
	if s == nil {
		giveUp()
		b.log.Info(b.kind+".zone_left", slog.String("reason", "another source was chosen"))
		return
	}
	s.own, s.former = append(s.own, t.url), true
	b.keep.keep(t, s) // before the first change
	if err := t.start(ctx, b.log, b.volume); err != nil {
		s.woken = t.woken
		b.restore(ctx, t, s)
		b.owners.release(t.zone.UDN, b.id())
		b.failed(ctx, err)
		return
	}
	t.learnSource(ctx, s)
	s.former = false
	b.keep.keep(t, s)
	b.t, b.s, b.last = t, s, ""
	b.away, b.stopped, b.idle = false, false, 0
	b.playing.Store(true)
}

// original returns what t's room is to get back: what it has now, or what it
// had before an earlier session that could not put it back. It returns nil if
// the room is to be left alone, because somebody chose a source for it while
// the session waited for the zone or the zone did not answer.
func (b *bridge) original(ctx context.Context, t *target, waited bool) (*saved, error) {
	if waited && t.formed == nil {
		// Who ends a session stops the zone. If it plays, somebody else
		// started that.
		uri, state, err := t.now(ctx)
		if err != nil {
			return nil, err
		}
		if runs(state) && !t.ours(uri) {
			return nil, nil //nolint:nilnil // documented
		}
	}
	s, err := t.save(ctx, b.log)
	if err != nil {
		return nil, err
	}
	s.power = b.keep.power(t.zone.Room.UDN, s.power)
	uri := s.media.CurrentURI
	former, outage := b.s, b.s != nil
	b.s = nil
	if !outage {
		former = b.keep.inherit(t.zone.Room.UDN, uri)
	}
	switch {
	case former == nil:
		if t.ours(uri) {
			// Left by a process that ended hard: what was there before is
			// not known.
			s.media = upnp.MediaInfo{}
		}
		return s, nil
	case former.foreign(uri, ""):
		b.keep.forget(former)
		if outage {
			return nil, nil //nolint:nilnil // documented
		}
		return s, nil
	}
	if former.formed && t.formed == nil {
		t.formed = &t.zone.Room
	}
	t.woken = t.woken || former.woken
	former.tries = 0
	return former, nil
}

// look checks that the zone still plays our stream. After an outage of the
// host or the speaker the room is taken again. Without one, a stop or another
// source was chosen in the app, and the room is left to that.
func (b *bridge) look(ctx context.Context) {
	if b.t == nil || b.paused {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, b.o.restoreTimeout()/2)
	defer cancel()
	t := b.t
	if b.away {
		// Ports are dynamic and a zone formed anew has a new UDN; whether an
		// outage changes them is not measured, so look both up again.
		o := b.o
		o.formZone = false
		now, err := resolve(ctx, b.log, o)
		var nz *zone.NoZoneError
		switch {
		case errors.As(err, &nz):
			b.takeAgain(ctx)
			return
		case err != nil:
			return
		case now.zone.UDN != t.zone.UDN:
			b.takeAgain(ctx)
			return
		}
		now.formed, now.woken = t.formed, t.woken
		t = now
	}
	uri, state, err := t.now(ctx)
	starting := state == "TRANSITIONING"
	switch {
	case err != nil:
		if !b.away && ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) && !b.away {
			b.away, b.idle = true, 0
			b.log.Warn(b.kind+".zone_away", slog.String("err", err.Error()))
		}
	case b.s.foreign(uri, state):
		b.leave()
	case uri != "" && state == "PLAYING", uri != "" && starting && !b.away:
		if b.away {
			b.log.Info(b.kind + ".zone_back")
		}
		b.t, b.away, b.stopped = t, false, false
	case b.away && starting && b.idle < 3:
		b.idle++ // an address the host cannot reach stays like this
	case b.away:
		b.takeAgain(ctx)
	case !b.stopped:
		b.stopped = true
		b.log.Info(b.kind+".zone_stopped", slog.String("state", state))
	}
}

// takeAgain takes the room over anew after an outage and keeps what it had
// before the session.
func (b *bridge) takeAgain(ctx context.Context) {
	b.log.Info(b.kind + ".zone_again")
	b.lose()
	b.takeOver(ctx)
}

// lose gives the zone up without touching it, and keeps what it had before.
func (b *bridge) lose() {
	b.s.formed, b.s.woken = b.t.formed != nil, b.t.woken
	b.owners.release(b.t.zone.UDN, b.id())
	b.t, b.away, b.stopped = nil, false, false
	b.playing.Store(false)
}

// leave leaves the zone to the source somebody chose for it.
func (b *bridge) leave() {
	b.log.Info(b.kind+".zone_left", slog.String("reason", "another source was chosen"))
	b.lose()
	b.keep.forget(b.s)
	b.s = nil
}

// end gives the zone up when the session ends: to another receiver of the
// zone whose session is active, else by restoring it. On shutdown the zone is
// always restored, since the other bridges stop too.
func (b *bridge) end(ctx context.Context, shutdown bool) {
	b.stopWaiting(ctx)
	if b.t == nil {
		if b.s != nil { // lost in an outage
			b.keep.later(b.s) //nolint:contextcheck // outlives the session
			b.s = nil
		}
		return
	}
	rctx, cancel := b.o.restoreContext(ctx)
	defer cancel()
	if !shutdown {
		if uri, state, err := b.t.now(rctx); err == nil && b.s.foreign(uri, state) {
			b.leave()
			return
		}
	}
	t, s := b.t, b.s
	if shutdown || !b.owners.handOff(t.zone.UDN, b.id(), &handoff{t: t, s: s}) {
		b.restore(ctx, t, s)
		b.owners.release(t.zone.UDN, b.id())
	} else {
		b.log.Info(b.kind+".zone_handed_off", slog.String("zone", t.zone.UDN))
	}
	b.t, b.s, b.away, b.stopped = nil, nil, false, false
	b.playing.Store(false)
}

// restore puts a room back, or leaves that to the keeper if the room does
// not answer. When the process ends, it tries for as long as there is time;
// after that the file is left for the next start.
func (b *bridge) restore(ctx context.Context, t *target, s *saved) {
	rctx, cancel := b.o.restoreContext(ctx)
	defer cancel()
	err := t.restore(rctx, b.log, s)
	for err != nil && ctx.Err() != nil && sleep(rctx, time.Second) == nil {
		err = t.restore(rctx, b.log, s)
	}
	if err == nil {
		b.keep.restored(t.zone.Room.UDN, s)
		b.keep.forget(s)
		return
	}
	b.log.Warn("play.not_restored", slog.String("room", t.zone.Room.Name), slog.String("err", err.Error()))
	s.formed, s.woken = t.formed != nil, t.woken
	b.keep.later(s) //nolint:contextcheck // outlives the session
}

// stopWaiting withdraws from the zones we wait for.
func (b *bridge) stopWaiting(ctx context.Context) {
	b.freed, b.retry, b.busy, b.last = nil, nil, "", ""
	b.putBackOrphans(ctx, "")
}

// putBackOrphans withdraws from every zone but except. What was handed to
// us there, but never taken, is put back.
func (b *bridge) putBackOrphans(ctx context.Context, except string) {
	for _, ho := range b.owners.unwait(b.id(), except) {
		b.restore(ctx, ho.t, ho.s)
	}
}

// pause pauses the zone. Leaving it to play the silence that follows would
// let it play out what it has buffered first.
func (b *bridge) pause(ctx context.Context) {
	b.paused = true
	if b.t == nil {
		b.stopWaiting(ctx) // resume asks for the zone again
		return
	}
	err := upnp.Pause(ctx, b.t.hc, b.t.zone.Transport)
	b.log.Info(b.kind+".paused", slog.Any("err", err))
}

// resume plays the zone again, or takes it over if the session was paused
// before it got the zone. A zone that does not play again is given up and
// taken over anew.
func (b *bridge) resume(ctx context.Context) {
	b.paused = false
	if b.t == nil {
		b.takeOver(ctx)
		return
	}
	start := time.Now()
	err := b.t.play(ctx, b.log)
	if err != nil {
		if ctx.Err() == nil {
			b.log.Error(b.kind+".resume", slog.String("err", err.Error()))
			b.end(ctx, false)
			b.takeOver(ctx)
		}
		return
	}
	b.log.Info(b.kind+".resumed", slog.Duration("after", time.Since(start).Round(10*time.Millisecond)))
}

func (b *bridge) setVolume(ctx context.Context, v int) {
	b.volume = v
	if b.t == nil {
		return
	}
	err := upnp.SetVolume(ctx, b.t.hc, b.t.zone.Rendering, v)
	b.log.Info("play.volume", slog.Int("zone", v), slog.Any("err", err))
}

// logStats logs the stream counters at debug level every 10 s, and audio
// dropped beyond the receiver's buffer at info level while the zone plays it
// (an idle receiver drops by design): dropped audio is an audible gap, and how often it happens is not measured yet.
func logStats(ctx context.Context, log *slog.Logger, rcv receiver, playing func() bool) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	var last stream.LiveStats
	bps := float64(rcv.source.Format().BytesPerSecond())
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s := rcv.source.Stats()
			if d := s.Dropped - last.Dropped; d > 0 && playing() {
				log.Info(rcv.kind+".dropped", slog.Duration("audio", time.Duration(float64(d)/bps*float64(time.Second)).Round(time.Millisecond)),
					slog.Duration("in_10s", time.Duration(float64(s.In-last.In)/bps*float64(time.Second)).Round(time.Millisecond)))
			}
			last = s
			log.Debug(rcv.kind+".stats", slog.Int64("in", s.In), slog.Int64("out", s.Out),
				slog.Int64("silence", s.Silence), slog.Int64("dropped", s.Dropped), slog.Int("peak", int(s.Peak)))
		}
	}
}

// startAnnouncer runs the announcer next to the receivers and returns the
// function to call once those have ended. With receivers it then stops the
// announcer, so that a process whose receivers all failed exits and is
// restarted by its supervisor; without any it waits for ctx.
func startAnnouncer(ctx context.Context, receivers bool, run func(context.Context)) (finish func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx)
	}()
	return func() {
		if receivers {
			cancel()
		}
		<-done
		cancel()
	}
}

// announceInterval is the time between two mDNS queries of the announcer.
const announceInterval = 30 * time.Second

// speakerAddrs returns the function that reads the addresses of all devices
// the host lists. It keeps to one client, and so to one session at the host.
func speakerAddrs(c *host.Client) func(context.Context) ([]netip.Addr, error) {
	return func(ctx context.Context) ([]netip.Addr, error) {
		dl, err := c.ListDevices(ctx)
		if err != nil {
			return nil, err
		}
		return deviceAddrs(dl), nil
	}
}

// deviceAddrs returns the distinct IPv4 addresses in the location URLs.
func deviceAddrs(dl *host.DeviceList) []netip.Addr {
	var addrs []netip.Addr
	for _, d := range dl.Devices {
		u, err := url.Parse(d.Location)
		if err != nil {
			continue
		}
		ip, err := netip.ParseAddr(u.Hostname())
		if err == nil && ip.Is4() && !slices.Contains(addrs, ip) {
			addrs = append(addrs, ip)
		}
	}
	return addrs
}

// warnNativeSpotify logs a warning for each room whose renderer the host
// reports with spotifyConnect set: it has Spotify Connect of its own, and
// the app then lists the room twice. The receiver starts anyway.
func warnNativeSpotify(ctx context.Context, log *slog.Logger, addr string, rooms []string) {
	if len(rooms) == 0 {
		return
	}
	hc := &http.Client{Timeout: 5 * time.Second}
	c, err := host.New("http://"+net.JoinHostPort(addr, strconv.Itoa(host.DefaultPort)), hc)
	if err != nil {
		log.Warn("spotify.native_check", slog.String("err", err.Error()))
		return
	}
	zc, err := c.GetZones(ctx)
	if err != nil {
		log.Warn("spotify.native_check", slog.String("err", err.Error()))
		return
	}
	for _, room := range nativeSpotifyRooms(zc, rooms) {
		log.Warn("spotify.native", slog.String("room", room), slog.String("hint", "the room has Spotify Connect of its own"))
	}
}

// nativeSpotifyRooms returns those of rooms with a renderer whose
// spotifyConnect attribute is set.
func nativeSpotifyRooms(zc *host.ZoneConfig, rooms []string) []string {
	all := zc.UnassignedRooms
	for _, z := range zc.Zones {
		all = append(all, z.Rooms...)
	}
	var native []string
	for _, name := range rooms {
		for _, r := range all {
			if r.Name == name && slices.ContainsFunc(r.Renderers, func(rd host.Renderer) bool { return rd.SpotifyConnect != "" }) {
				native = append(native, name)
				break
			}
		}
	}
	return native
}
