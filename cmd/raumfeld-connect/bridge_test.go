// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"slices"
	"testing"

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
