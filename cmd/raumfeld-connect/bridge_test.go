// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"context"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/SukramJ/go-raumfeld-connect/internal/host"
)

func TestNativeSpotifyRooms(t *testing.T) {
	t.Parallel()
	zc := &host.ZoneConfig{
		Zones: []host.Zone{{Rooms: []host.Room{
			{Name: "Wohnzimmer", Renderers: []host.Renderer{{SpotifyConnect: "active"}}},
			{Name: "Küche", Renderers: []host.Renderer{{}}},
		}}},
		UnassignedRooms: []host.Room{{Name: "Bad", Renderers: []host.Renderer{{}, {SpotifyConnect: "active"}}}},
	}
	got := nativeSpotifyRooms(zc, []string{"Küche", "Bad", "Wohnzimmer", "Flur"})
	if want := []string{"Bad", "Wohnzimmer"}; !slices.Equal(got, want) {
		t.Errorf("nativeSpotifyRooms = %q, want %q", got, want)
	}
}

func TestDeviceAddrs(t *testing.T) {
	t.Parallel()
	got := deviceAddrs(&host.DeviceList{Devices: []host.Device{
		{Location: "http://192.0.2.66:53310/a.xml"},
		{Location: "http://192.0.2.65:55507/b.xml"},
		{Location: "http://192.0.2.66:52600/c.xml"},
		{Location: "http://[2001:db8::1]:1/d.xml"},
		{Location: ""},
	}})
	want := []netip.Addr{netip.MustParseAddr("192.0.2.66"), netip.MustParseAddr("192.0.2.65")}
	if !slices.Equal(got, want) {
		t.Errorf("deviceAddrs = %v, want %v", got, want)
	}
}

func TestAnnouncerEndsWithTheReceivers(t *testing.T) {
	t.Parallel()
	run := func(ctx context.Context) { <-ctx.Done() }
	ends := func(finish func()) bool {
		done := make(chan struct{})
		go func() { finish(); close(done) }()
		select {
		case <-done:
			return true
		case <-time.After(200 * time.Millisecond):
			return false
		}
	}
	if !ends(startAnnouncer(t.Context(), true, run)) {
		t.Error("the announcer keeps the process alive after every receiver ended")
	}
	if ends(startAnnouncer(t.Context(), false, run)) {
		t.Error("the announcer ended although it runs alone")
	}
}
