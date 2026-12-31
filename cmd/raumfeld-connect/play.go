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
}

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
			return nil, err
		}
	}
	path := o.path
	if path == "" {
		path = "/stream.wav"
	}
	url := fmt.Sprintf("http://%s%s", net.JoinHostPort(addr, strconv.Itoa(o.port)), path)
	return &target{hc: hc, host: c, zone: z, url: url, formed: formed}, nil
}

// formZone puts the room into a zone of its own and waits until getZones
// and listDevices show its zone renderer.
func formZone(ctx context.Context, c *host.Client, hc *http.Client, room host.Room, log *slog.Logger) (*zone.Zone, error) {
	start := time.Now()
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

// saved is a zone's state before we took it over.
type saved struct {
	media  upnp.MediaInfo
	volume int
	power  string
}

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

// restore puts back URI, metadata, volume and standby, even when ctx is
// already cancelled.
func (t *target) restore(ctx context.Context, log *slog.Logger, s *saved) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	errs := []error{
		upnp.SetAVTransportURI(rctx, t.hc, t.zone.Transport, s.media.CurrentURI, s.media.CurrentURIMetaData),
		upnp.Stop(rctx, t.hc, t.zone.Transport),
		upnp.SetVolume(rctx, t.hc, t.zone.Rendering, s.volume),
	}
	power := s.power
	if power == "" && t.woken {
		power = "MANUAL_STANDBY" // unknown, but the room was not awake
	}
	switch power {
	case "AUTOMATIC_STANDBY":
		errs = append(errs, upnp.EnterAutomaticStandby(rctx, t.hc, t.zone.Transport, t.zone.Room.UDN))
	case "MANUAL_STANDBY":
		errs = append(errs, upnp.EnterManualStandby(rctx, t.hc, t.zone.Transport, t.zone.Room.UDN))
	}
	// Standby goes through the zone renderer, so the room leaves the zone
	// last (measured in this order, 2026-10-15).
	if t.formed != nil {
		errs = append(errs, t.host.DropRoom(rctx, t.zone.Room.UDN))
	}
	log.Info("play.restored", slog.Any("err", errors.Join(errs...)))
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

// serve runs the stream server until the returned stop is called.
func serve(log *slog.Logger, port int, h http.Handler) (stop func()) {
	srv := &http.Server{
		Addr:              net.JoinHostPort("", strconv.Itoa(port)),
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		// No WriteTimeout or ReadTimeout: both would end a stream.
		IdleTimeout: idleTimeout,
	}
	limitConns(srv, maxConns)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("play.listen", slog.String("err", err.Error()))
		}
	}()
	return func() { _ = srv.Close() }
}

// playTone streams a paced test tone to the room's zone and restores the
// zone afterwards.
func playTone(ctx context.Context, log *slog.Logger, o playOptions) error {
	t, err := resolve(ctx, log, o)
	if err != nil {
		return err
	}
	s, err := t.save(ctx, log)
	if err != nil {
		return err
	}
	stop := serve(log, o.port, stream.NewHandler(stream.NewTone(440, 0.1, o.duration), log))
	defer stop()
	defer t.restore(ctx, log, s)

	start := time.Now()
	if err := t.start(ctx, log, o.volume); err != nil {
		return err
	}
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
