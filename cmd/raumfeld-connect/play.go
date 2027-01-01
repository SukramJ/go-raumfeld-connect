// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/SukramJ/go-raumfeld-connect/internal/host"
	"github.com/SukramJ/go-raumfeld-connect/internal/stream"
	"github.com/SukramJ/go-raumfeld-connect/internal/upnp"
	"github.com/SukramJ/go-raumfeld-connect/internal/zone"
)

type playOptions struct {
	host      string
	hostPort  int // API port of host, default host.DefaultPort
	room      string
	duration  time.Duration
	port      int
	advertise string
	volume    int    // -1 = leave unchanged
	path      string // stream path on port, default /stream.wav
	formZone  bool   // put a room that is in no zone into a zone of its own

	pause   time.Duration // between two looks at a zone and two tries, default retryDelay
	restore time.Duration // to put a zone back, default restoreTime
}

const (
	// retryDelay lies between a failed takeover and the next one, and
	// between two looks at a zone that plays our stream.
	retryDelay  = 5 * time.Second
	restoreTime = 10 * time.Second
)

func (o playOptions) retryPause() time.Duration     { return cmp.Or(o.pause, retryDelay) }
func (o playOptions) restoreTimeout() time.Duration { return cmp.Or(o.restore, restoreTime) }

// target is a room's zone and the address its renderer fetches our stream
// from.
type target struct {
	hc   *http.Client
	host *host.Client
	zone *zone.Zone
	// formed is the room as it was before we put it into a zone of its
	// own, nil if it already had one.
	formed *host.Room
	url    string
	// woken is set when play had to wake the room, whatever powerState said.
	woken bool
}

// resolve looks up the room's zone now; zone membership can change while
// the bridge runs.
func resolve(ctx context.Context, log *slog.Logger, o playOptions) (*target, error) {
	hc := &http.Client{Timeout: 5 * time.Second}
	hostPort := o.hostPort
	if hostPort == 0 {
		hostPort = host.DefaultPort
	}
	c, err := host.New("http://"+net.JoinHostPort(o.host, strconv.Itoa(hostPort)), hc)
	if err != nil {
		return nil, err
	}
	z, err := zone.ForRoom(ctx, c, hc, o.room)
	var (
		nz     *zone.NoZoneError
		formed *host.Room
	)
	if errors.As(err, &nz) && o.formZone {
		formed = &nz.Room
		z, err = formZone(ctx, c, hc, nz.Room, log)
	}
	if err != nil {
		return nil, err
	}
	addr := o.advertise
	if addr == "" {
		if addr, err = localAddrTowards(ctx, o.host); err != nil {
			if formed != nil {
				unformZone(ctx, c, *formed, log)
			}
			return nil, err
		}
	}
	path := o.path
	if path == "" {
		path = "/stream.wav"
	}
	streamURL := fmt.Sprintf("http://%s%s", net.JoinHostPort(addr, strconv.Itoa(o.port)), path)
	return &target{hc: hc, host: c, zone: z, url: streamURL, formed: formed}, nil
}

// formZone puts the room into a zone of its own and waits until getZones
// and listDevices show its zone renderer. If that fails, the room leaves the
// zone again.
func formZone(ctx context.Context, c *host.Client, hc *http.Client, room host.Room, log *slog.Logger) (z *zone.Zone, err error) {
	start := time.Now()
	defer func() {
		if err != nil {
			unformZone(ctx, c, room, log)
		}
	}()
	if err := c.ConnectRoomToNewZone(ctx, room.UDN); err != nil {
		return nil, err
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
		z, err := zone.ForRoom(ctx, c, hc, room.Name)
		if err == nil {
			log.Info("play.zone_formed", slog.String("zone", z.UDN), slog.Duration("after", time.Since(start).Round(10*time.Millisecond)))
			return z, nil
		}
		if time.Since(start) > 10*time.Second {
			return nil, fmt.Errorf("room %q: no zone 10 s after connectRoomsToZone: %w", room.Name, err)
		}
	}
}

// unformZone takes the room out of the zone formed for it, even when ctx is
// already cancelled.
func unformZone(ctx context.Context, c *host.Client, room host.Room, log *slog.Logger) {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := c.DropRoom(dctx, room.UDN)
	log.Info("play.zone_dropped", slog.String("room", room.Name), slog.Any("err", err))
}

// saved is a zone's state before we took it over.
type saved struct {
	media  upnp.MediaInfo
	volume int
	power  string

	// For putting it back without the target that took the zone over.
	key    string // names the room, see stateKey
	room   string
	formed bool // as target.formed != nil
	woken  bool // as target.woken

	// own are the sources that are our stream: the address we set, and what
	// the renderer showed while it played it. That both are equal is not
	// measured.
	own []string
	// former is set while the zone may still or again show its former source:
	// before we have set ours, and when a later step of restore has failed.
	former bool
	tries  int // of putting it back that the renderer answered
}

func (s *saved) owns(uri string) bool { return slices.Contains(s.own, uri) }

// foreign reports whether uri, in the transport state given, is a source
// somebody else chose while the zone was ours. No source at all is none, and
// neither is the former one, unless somebody plays it.
func (s *saved) foreign(uri, state string) bool {
	switch uri {
	case "":
		return false
	case s.media.CurrentURI:
		return !s.former && !s.owns(uri) && runs(state)
	}
	return !s.owns(uri)
}

// runs reports whether a zone in this transport state plays or is about to.
func runs(state string) bool { return state == "PLAYING" || state == "TRANSITIONING" }

func (t *target) save(ctx context.Context, log *slog.Logger) (*saved, error) {
	media, err := upnp.GetMediaInfo(ctx, t.hc, t.zone.Transport)
	if err != nil {
		return nil, err
	}
	vol, err := upnp.GetVolume(ctx, t.hc, t.zone.Rendering)
	if err != nil {
		return nil, err
	}
	s := &saved{media: media, volume: vol, power: t.zone.Room.PowerState}
	// A room we put into a zone is restored to its power state from before
	// that. Once (2026-10-15, right after the app dissolved a group) it read
	// empty, and the room stayed ACTIVE after restore; a later ungroup by
	// dropRoomJob kept powerState throughout (polled every 100 ms for 10 s).
	// Without a value, keep the state read in the new zone before playing.
	if t.formed != nil {
		if t.formed.PowerState != "" {
			s.power = t.formed.PowerState
		} else {
			log.Warn("play.power_unknown", slog.String("room", t.formed.Name), slog.String("using", s.power))
		}
	}
	log.Info("play.orig", slog.String("uri", s.media.CurrentURI), slog.Int("volume", s.volume), slog.String("power", s.power))
	return s, nil
}

// restoreContext is what a zone is put back in: also when ctx has ended.
func (o playOptions) restoreContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), o.restoreTimeout())
}

// restore puts back URI, metadata, volume and standby. It leaves a zone
// alone for which somebody chose another source meanwhile. It returns an
// error if a step failed and is worth another try; what the renderer refuses
// with a UPnP error is logged only.
func (t *target) restore(ctx context.Context, log *slog.Logger, s *saved) error {
	uri, state, err := t.now(ctx)
	if final(err) != nil {
		return err
	}
	s.tries++
	if err == nil && s.foreign(uri, state) {
		log.Info("play.left_alone", slog.String("room", t.zone.Room.Name), slog.String("reason", "another source was chosen"))
		return nil
	}
	var refused []error
	for _, step := range t.restoreSteps(ctx, s) {
		err := step()
		if final(err) != nil {
			return err
		}
		if err != nil {
			refused = append(refused, err)
		}
		s.former = true // from the first step on, which is the source
	}
	log.Info("play.restored", slog.Any("err", errors.Join(refused...)))
	return nil
}

// final drops an error that is the renderer's own answer.
func final(err error) error {
	var refused *upnp.Error
	if errors.As(err, &refused) {
		return nil
	}
	return err
}

func (t *target) restoreSteps(ctx context.Context, s *saved) []func() error {
	steps := []func() error{
		func() error {
			return upnp.SetAVTransportURI(ctx, t.hc, t.zone.Transport, s.media.CurrentURI, s.media.CurrentURIMetaData)
		},
		func() error { return upnp.Stop(ctx, t.hc, t.zone.Transport) },
		func() error { return upnp.SetVolume(ctx, t.hc, t.zone.Rendering, s.volume) },
	}
	power := s.power
	if power == "" && t.woken {
		power = "MANUAL_STANDBY" // unknown, but the room was not awake
	}
	switch power {
	case "AUTOMATIC_STANDBY":
		steps = append(steps, func() error { return upnp.EnterAutomaticStandby(ctx, t.hc, t.zone.Transport, t.zone.Room.UDN) })
	case "MANUAL_STANDBY":
		steps = append(steps, func() error { return upnp.EnterManualStandby(ctx, t.hc, t.zone.Transport, t.zone.Room.UDN) })
	}
	// Standby goes through the zone renderer, so the room leaves the zone
	// last (measured in this order, 2026-10-15).
	if t.formed != nil {
		steps = append(steps, func() error { return t.host.DropRoom(ctx, t.zone.Room.UDN) })
	}
	return steps
}

// now reads the source and the transport state of the zone.
func (t *target) now(ctx context.Context) (uri, state string, err error) {
	media, err := upnp.GetMediaInfo(ctx, t.hc, t.zone.Transport)
	if err != nil {
		return "", "", err
	}
	ti, err := upnp.GetTransportInfo(ctx, t.hc, t.zone.Transport)
	return media.CurrentURI, ti.State, err
}

// learnSource notes what the zone shows as its source while it plays our
// stream.
func (t *target) learnSource(ctx context.Context, s *saved) {
	media, err := upnp.GetMediaInfo(ctx, t.hc, t.zone.Transport)
	if err == nil && media.CurrentURI != "" && !s.owns(media.CurrentURI) {
		s.own = append(s.own, media.CurrentURI)
	}
}

// ours reports whether uri is served by this process's stream server, for
// any receiver. An earlier process that ended hard can have left it.
func (t *target) ours(uri string) bool {
	a, err := url.Parse(uri)
	if err != nil || a.Host == "" {
		return false
	}
	b, err := url.Parse(t.url)
	return err == nil && a.Host == b.Host
}

// start points the zone at our stream, at volume unless it is negative.
// A room in manual standby is woken first and should reach ACTIVE before
// Play: Play alone, or right after LeaveStandby, leaves the transport
// STOPPED; ACTIVE came ~0.9 s after LeaveStandby (measured 2026-10-15).
// Automatic standby wakes on Play.
func (t *target) start(ctx context.Context, log *slog.Logger, volume int) error {
	if t.zone.Room.PowerState == "MANUAL_STANDBY" {
		if err := t.wake(ctx, log); err != nil {
			return err
		}
	}
	if volume >= 0 {
		if err := upnp.SetVolume(ctx, t.hc, t.zone.Rendering, volume); err != nil {
			return err
		}
	}
	if err := upnp.SetAVTransportURI(ctx, t.hc, t.zone.Transport, t.url, ""); err != nil {
		return err
	}
	if err := t.play(ctx, log); err != nil {
		return err
	}
	log.Info("play.started", slog.String("room", t.zone.Room.Name), slog.String("url", t.url))
	return nil
}

// statusStandby is the transport status after a Play the zone renderer did
// not act on; seen with powerState MANUAL_STANDBY, ACTIVE and empty.
const statusStandby = "Please turn on a device."

const (
	playTimeout = 15 * time.Second // for play to get past statusStandby
	playPoll    = 250 * time.Millisecond
	// wakeDelay lies between LeaveStandby and the next Play.
	wakeDelay = time.Second
)

// play sends Play and waits until the transport is PLAYING. While it is
// STOPPED with statusStandby, it repeats LeaveStandby and Play. powerState
// cannot replace this check: on 2026-12-19 a Play ~0.3 s after getZones
// showed ACTIVE ended in statusStandby, and so did one for a room whose
// powerState was empty; there, 60 s of repeated Play alone did not help.
// A transport in any other state after playTimeout is not an error here.
func (t *target) play(ctx context.Context, log *slog.Logger) error {
	if err := upnp.Play(ctx, t.hc, t.zone.Transport); err != nil {
		return err
	}
	start := time.Now()
	for tries := 0; ; {
		if err := sleep(ctx, playPoll); err != nil {
			return err
		}
		ti, err := upnp.GetTransportInfo(ctx, t.hc, t.zone.Transport)
		if err != nil {
			return err
		}
		refused := ti.State == "STOPPED" && ti.Status == statusStandby
		switch {
		case ti.State == "PLAYING":
			if tries > 0 {
				log.Info("play.woken", slog.Int("tries", tries), slog.Duration("after", time.Since(start).Round(10*time.Millisecond)))
			}
			log.Info("play.playing", slog.Duration("after", time.Since(start).Round(10*time.Millisecond)))
			return nil
		case time.Since(start) > playTimeout:
			if refused {
				return fmt.Errorf("room %q still in standby after %d wake attempts: %s", t.zone.Room.Name, tries, ti.Status)
			}
			log.Warn("play.not_playing", slog.String("state", ti.State), slog.String("status", ti.Status))
			return nil
		case !refused:
			continue
		}
		tries++
		t.woken = true
		log.Info("play.standby", slog.Int("try", tries), slog.Duration("after", time.Since(start).Round(10*time.Millisecond)))
		if err := upnp.LeaveStandby(ctx, t.hc, t.zone.Transport, t.zone.Room.UDN); err != nil {
			return err
		}
		if err := sleep(ctx, wakeDelay); err != nil {
			return err
		}
		if err := upnp.Play(ctx, t.hc, t.zone.Transport); err != nil {
			return err
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// wake leaves manual standby and waits until getZones reports the room
// ACTIVE, 5 s at most; play deals with a room that is not awake then.
func (t *target) wake(ctx context.Context, log *slog.Logger) error {
	start := time.Now()
	if err := upnp.LeaveStandby(ctx, t.hc, t.zone.Transport, t.zone.Room.UDN); err != nil {
		return err
	}
	for time.Since(start) < 5*time.Second {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		zc, err := t.host.GetZones(ctx)
		if err != nil {
			return err
		}
		for _, z := range zc.Zones {
			for _, r := range z.Rooms {
				if r.UDN == t.zone.Room.UDN && r.PowerState == "ACTIVE" {
					log.Info("play.awake", slog.Duration("after", time.Since(start).Round(10*time.Millisecond)))
					return nil
				}
			}
		}
	}
	log.Warn("play.not_awake", slog.Duration("after", time.Since(start).Round(10*time.Millisecond)))
	return nil
}

// watch logs transport state changes until deadline and returns the last
// state seen.
func (t *target) watch(ctx context.Context, log *slog.Logger, start, deadline time.Time) (string, error) {
	var last string
	for time.Now().Before(deadline) {
		ti, err := upnp.GetTransportInfo(ctx, t.hc, t.zone.Transport)
		if err != nil {
			return last, err
		}
		if ti.State != last {
			log.Info("play.state", slog.String("state", ti.State), slog.Duration("after", time.Since(start).Round(10*time.Millisecond)))
			last = ti.State
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return last, nil
}

// serve runs the stream server until the returned stop is called. A port
// that cannot be had is an error: a zone would be taken over and stay silent.
func serve(ctx context.Context, log *slog.Logger, port int, h http.Handler) (stop func(), err error) {
	srv := &http.Server{
		Addr:              net.JoinHostPort("", strconv.Itoa(port)),
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		// No WriteTimeout or ReadTimeout: both would end a stream.
		IdleTimeout: idleTimeout,
	}
	limitConns(srv, maxConns)
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		return nil, fmt.Errorf("stream port %d: %w", port, err)
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("play.listen", slog.String("err", err.Error()))
		}
	}()
	return func() { _ = srv.Close() }, nil
}

// playTone streams a paced test tone to the room's zone and restores the
// zone afterwards.
func playTone(ctx context.Context, log *slog.Logger, o playOptions) error {
	stop, err := serve(ctx, log, o.port, stream.NewHandler(stream.NewTone(440, 0.1, o.duration), log))
	if err != nil {
		return err
	}
	defer stop()
	t, err := resolve(ctx, log, o)
	if err != nil {
		return err
	}
	s, err := t.save(ctx, log)
	if err != nil {
		return err
	}
	s.own = []string{t.url}
	defer func() {
		rctx, cancel := o.restoreContext(ctx)
		defer cancel()
		if err := t.restore(rctx, log, s); err != nil {
			log.Warn("play.not_restored", slog.String("err", err.Error()))
		}
	}()

	start := time.Now()
	if err := t.start(ctx, log, o.volume); err != nil {
		return err
	}
	t.learnSource(ctx, s)
	_, err = t.watch(ctx, log, start, start.Add(o.duration+2*time.Second))
	return err
}

// localAddrTowards returns this machine's address on the route to target,
// the address a renderer reaching back to us must use.
func localAddrTowards(ctx context.Context, target string) (string, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "udp", net.JoinHostPort(target, strconv.Itoa(host.DefaultPort)))
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	ua, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return "", fmt.Errorf("local address %v", conn.LocalAddr())
	}
	return ua.IP.String(), nil
}
