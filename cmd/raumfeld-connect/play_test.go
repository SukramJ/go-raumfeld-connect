// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/SukramJ/go-raumfeld-connect/internal/host"
	"github.com/SukramJ/go-raumfeld-connect/internal/upnp"
	"github.com/SukramJ/go-raumfeld-connect/internal/zone"
)

// fakeTransport answers Play with 200 always, but plays only after enough
// LeaveStandby calls.
type fakeTransport struct {
	mu      sync.Mutex
	asleep  int // LeaveStandby calls still needed
	state   string
	status  string
	actions []string // without the Get ones
	noPlay  bool     // answer Play with 500
}

func (f *fakeTransport) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _ = io.Copy(io.Discard, r.Body)
	_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPACTION"), `"`), "#")
	var out string
	switch action {
	case "GetTransportInfo":
		out = "<CurrentTransportState>" + f.state + "</CurrentTransportState><CurrentTransportStatus>" + f.status +
			"</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"
	case "GetMediaInfo":
		out = "<NrTracks>0</NrTracks><MediaDuration></MediaDuration><CurrentURI></CurrentURI><CurrentURIMetaData></CurrentURIMetaData>"
	case "LeaveStandby":
		f.asleep--
	case "Play":
		if f.noPlay {
			http.Error(w, "", http.StatusInternalServerError)
			return
		}
		f.state, f.status = "PLAYING", "OK"
		if f.asleep > 0 {
			f.state, f.status = "STOPPED", statusStandby
		}
	}
	if !strings.HasPrefix(action, "Get") {
		f.actions = append(f.actions, action)
	}
	_, _ = fmt.Fprintf(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:%[1]sResponse xmlns:u="%[2]s">%[3]s</u:%[1]sResponse></s:Body></s:Envelope>`,
		action, upnp.ServiceAVTransport, out)
}

func TestStartWakesRoomThatRefusesPlay(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		asleep int
		want   []string
	}{
		{"awake", 0, []string{"SetAVTransportURI", "Play"}},
		{"second wake works", 2, []string{"SetAVTransportURI", "Play", "LeaveStandby", "Play", "LeaveStandby", "Play"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeTransport{asleep: c.asleep}
			srv := httptest.NewServer(f)
			defer srv.Close()
			// powerState empty, as read once from a room in standby.
			tg := &target{hc: srv.Client(), url: "http://x/", zone: &zone.Zone{
				Room:      host.Room{Name: "A", UDN: "uuid:a"},
				Transport: upnp.Service{Type: upnp.ServiceAVTransport, ControlURL: srv.URL},
				Rendering: upnp.Service{Type: upnp.ServiceRenderingControl, ControlURL: srv.URL},
			}}
			if err := tg.start(t.Context(), slog.New(slog.DiscardHandler), -1); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.actions, c.want) {
				t.Errorf("actions = %q, want %q", f.actions, c.want)
			}
			// The power state is unknown: standby again only if we woke it.
			if err := tg.restore(t.Context(), slog.New(slog.DiscardHandler), &saved{}); err != nil {
				t.Error(err)
			}
			if got := slices.Contains(f.actions, "EnterManualStandby"); got != (c.asleep > 0) {
				t.Errorf("restore entered standby = %v, want %v", got, c.asleep > 0)
			}
		})
	}
}

func TestBridgePauseResume(t *testing.T) {
	t.Parallel()
	f := &fakeTransport{state: "PLAYING", status: "OK"}
	srv := httptest.NewServer(f)
	defer srv.Close()
	b := &bridge{log: slog.New(slog.DiscardHandler), kind: "spotify", active: true, t: &target{
		hc: srv.Client(), zone: &zone.Zone{Transport: upnp.Service{Type: upnp.ServiceAVTransport, ControlURL: srv.URL}},
	}}
	b.pause(t.Context())
	if !b.paused {
		t.Error("not paused")
	}
	b.resume(t.Context())
	if want := []string{"Pause", "Play"}; b.paused || !slices.Equal(f.actions, want) {
		t.Errorf("paused = %v, actions = %q, want %q", b.paused, f.actions, want)
	}
}

func TestBridgeGivesUpZoneThatDoesNotResume(t *testing.T) {
	t.Parallel()
	f := &fakeTransport{state: "PAUSED_PLAYBACK", status: "OK", noPlay: true}
	srv := httptest.NewServer(f)
	defer srv.Close()
	svc := func(typ string) upnp.Service { return upnp.Service{Type: typ, ControlURL: srv.URL} }
	b := &bridge{
		log: slog.New(slog.DiscardHandler), kind: "spotify", active: true, paused: true, owners: newZoneOwners(),
		o: playOptions{host: "invalid.invalid", room: "A"}, // the new takeover fails here
		s: &saved{},
		t: &target{hc: srv.Client(), zone: &zone.Zone{
			UDN: "z", Transport: svc(upnp.ServiceAVTransport), Rendering: svc(upnp.ServiceRenderingControl),
		}},
	}
	b.owners.acquire("z", b.id())
	b.resume(t.Context())
	if _, _, ok := b.owners.acquire("z", "B"); b.t != nil || !ok {
		t.Errorf("zone kept after a failed resume (t = %v, free = %v)", b.t, ok)
	}
	if want := []string{"SetAVTransportURI", "Stop", "SetVolume"}; !slices.Equal(f.actions, want) {
		t.Errorf("actions = %q, want %q (restore)", f.actions, want)
	}
}
