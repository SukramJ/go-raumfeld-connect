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
// process ends is started again; when none is left running, runBridges
// returns an error.
func runBridges(ctx context.Context, log *slog.Logger, bc bridgeConfig, o playOptions) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	bc.airplay.Hook = strconv.Quote(exe) + " -airplay-hook"
	bc.spotify.Hook = exe
	warnNativeSpotify(ctx, log, o.host, bc.spotifyRooms)

	owners := newZoneOwners()
	mux := http.NewServeMux()
	defer serve(log, o.port, mux)()
	var (
		wg   sync.WaitGroup
		errs []error
		mu   sync.Mutex
	)
	var up atomic.Int32 // receivers running; those not started yet count
	up.Store(int32(len(bc.airplayRooms) + len(bc.spotifyRooms)))
	run := func(kind, room, path string, start func(context.Context) (receiver, error)) error {
		l := log.With(slog.String("room", room), slog.String("via", kind))
		ro := o
		ro.room, ro.path = room, path
		s := &supervised{
			log: l, kind: kind, room: room, start: start, up: &up,
			follow: func(ctx context.Context, rcv receiver) error { return runBridge(ctx, l, rcv, ro, owners) },
		}
		inst, err := s.launch(ctx)
		if err != nil {
			return err
		}
		mux.Handle(path, s)
		wg.Go(func() {
			if err := s.run(ctx, inst); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				stop()
			}
		})
		return nil
	}
	failed := func(err error) error {
		stop()
		wg.Wait()
		return errors.Join(append([]error{err}, errs...)...)
	}
	if bc.announce {
		defer startAnnouncer(ctx, len(bc.airplayRooms)+len(bc.spotifyRooms) > 0, func(ctx context.Context) {
			announce.Run(ctx, announce.Config{
				Bin: bc.avahi, Interval: announceInterval,
				Speakers: func(ctx context.Context) ([]netip.Addr, error) { return speakerAddrs(ctx, o.host) },
			}, log)
		})()
	}
	for i, room := range bc.airplayRooms {
		c := bc.airplay
		c.Name, c.Port = room, bc.airplay.Port+i
		if err := run("airplay", room, fmt.Sprintf("/airplay/%d.wav", i), func(ctx context.Context) (receiver, error) {
			rcv, err := airplay.Start(ctx, c, log.With(slog.String("room", room)))
			if err != nil {
				return receiver{}, err
			}
			return airplayReceiver(ctx, room, rcv, bc.maxVolume), nil
		}); err != nil {
			return failed(err)
		}
	}
	for i, room := range bc.spotifyRooms {
		c := bc.spotify
		c.Name = room
		if err := run("spotify", room, fmt.Sprintf("/spotify/%d.wav", i), func(ctx context.Context) (receiver, error) {
			rcv, err := spotify.Start(ctx, c, log.With(slog.String("room", room)))
			if err != nil {
				return receiver{}, err
			}
			return spotifyReceiver(ctx, room, rcv, bc.maxVolume), nil
		}); err != nil {
			return failed(err)
		}
	}
	wg.Wait()
	return errors.Join(errs...)
}

// airplayReceiver adapts an AirPlay receiver's hook events.
func airplayReceiver(ctx context.Context, room string, rcv *airplay.Receiver, maxVolume int) receiver {
	ch := make(chan sessionEvent)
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
	return receiver{kind: "airplay", room: room, source: rcv.Source, events: ch, wait: rcv.Wait}
}

// spotifyReceiver adapts a Spotify receiver's session changes.
func spotifyReceiver(ctx context.Context, room string, rcv *spotify.Receiver, maxVolume int) receiver {
	ch := make(chan sessionEvent)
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
	return receiver{kind: "spotify", room: room, source: rcv.Source, events: ch, wait: rcv.Wait}
}

// runBridge follows one receiver's session events until ctx ends or the
// receiver's process exits.
func runBridge(ctx context.Context, log *slog.Logger, rcv receiver, o playOptions, owners *zoneOwners) error {
	exited := make(chan error, 1)
	go func() { exited <- rcv.wait() }()
	b := &bridge{log: log, kind: rcv.kind, o: o, volume: o.volume, owners: owners}
	go logStats(ctx, log, rcv, b.playing.Load)

	// When only this receiver ends, a waiting one gets the zone.
	defer func() { b.end(ctx, ctx.Err() != nil) }()
	for {
		select {
		case <-ctx.Done():
			b.end(ctx, true)
			return <-exited
		case err := <-exited:
			return err
		case <-b.again:
			b.again = nil
			if b.active && !b.paused && b.t == nil {
				b.takeOver(ctx)
			}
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
	active bool // the session is active
	paused bool // the active session is paused

	// again is closed when another takeover may succeed: a zone we wait for
	// has been freed, or retryDelay has passed since we could not reach
	// ours. nil if there is nothing to wait for.
	again <-chan struct{}

	t       *target // nil while the zone is not ours
	s       *saved
	playing atomic.Bool // t != nil, for the stats goroutine
}

// retryDelay lies between a failed look-up of the zone and the next one.
const retryDelay = 5 * time.Second

// id names the receiver as a zone owner. A room can have two receivers.
func (b *bridge) id() string { return b.kind + " " + b.o.room }

func (b *bridge) takeOver(ctx context.Context) {
	if b.t != nil {
		return
	}
	t, err := resolve(ctx, b.log, b.o)
	if err != nil {
		b.log.Error(b.kind+".zone", slog.String("err", err.Error()))
		again := make(chan struct{})
		time.AfterFunc(retryDelay, func() { close(again) })
		b.again = again
		return
	}
	freed := b.owners.released() // before acquire, so that no release is missed
	owner, ho, ok := b.owners.acquire(t.zone.UDN, b.id())
	if !ok {
		b.owners.wait(t.zone.UDN, b.id())
		b.again = freed
		b.log.Info(b.kind+".zone_busy", slog.String("zone", t.zone.UDN), slog.String("owner", owner))
		return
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
	} else if s, err = t.save(ctx, b.log); err != nil {
		b.log.Error(b.kind+".zone", slog.String("err", err.Error()))
		b.owners.release(t.zone.UDN, b.id())
		return
	}
	if err := t.start(ctx, b.log, b.volume); err != nil {
		b.log.Error(b.kind+".zone", slog.String("err", err.Error()))
		t.restore(ctx, b.log, s)
		b.owners.release(t.zone.UDN, b.id())
		return
	}
	b.t, b.s = t, s
	b.playing.Store(true)
}

// end gives the zone up when the session ends: to another receiver of the
// zone whose session is active, else by restoring it. On shutdown the zone is
// always restored, since the other bridges stop too.
func (b *bridge) end(ctx context.Context, shutdown bool) {
	b.stopWaiting(ctx)
	if b.t == nil {
		return
	}
	if shutdown || !b.owners.handOff(b.t.zone.UDN, b.id(), &handoff{t: b.t, s: b.s}) {
		b.t.restore(ctx, b.log, b.s)
		b.owners.release(b.t.zone.UDN, b.id())
	} else {
		b.log.Info(b.kind+".zone_handed_off", slog.String("zone", b.t.zone.UDN))
	}
	b.t, b.s = nil, nil
	b.playing.Store(false)
}

// stopWaiting withdraws from the zones we wait for.
func (b *bridge) stopWaiting(ctx context.Context) {
	b.again = nil
	for _, ho := range b.owners.unwait(b.id()) {
		ho.t.restore(ctx, b.log, ho.s) // handed to us, but we never took it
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

// speakerAddrs reads the addresses of all devices the host lists.
func speakerAddrs(ctx context.Context, addr string) ([]netip.Addr, error) {
	hc := &http.Client{Timeout: 5 * time.Second}
	c, err := host.New("http://"+net.JoinHostPort(addr, strconv.Itoa(host.DefaultPort)), hc)
	if err != nil {
		return nil, err
	}
	dl, err := c.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	return deviceAddrs(dl), nil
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
