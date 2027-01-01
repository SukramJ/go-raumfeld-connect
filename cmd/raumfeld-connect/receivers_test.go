// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SukramJ/go-raumfeld-connect/internal/stream"
	"github.com/SukramJ/go-raumfeld-connect/internal/upnp"
)

// fakeHost is a Raumfeld host with one room, "A", and its zone renderer.
type fakeHost struct {
	*httptest.Server

	mu        sync.Mutex
	assigned  bool // the room is in a zone
	power     string
	uri       string
	volume    string
	state     string
	drops     int
	failures  int // getZones calls to answer with 500
	zone      string
	shown     bool   // the source was read while the zone played
	fail      string // SOAP action to answer with 500 once
	down      bool   // answer everything with 503
	refusals  int    // requests answered while down
	standbys  int    // EnterAutomaticStandby calls; the room does not show it
	downAfter string // goes down at this SOAP action
	dir       string // state directory of the receivers
	pause     time.Duration
}

var soapArg = regexp.MustCompile(`<(CurrentURI|DesiredVolume)>([^<]*)</`)

func newFakeHost(t *testing.T, assigned bool, power string) *fakeHost {
	t.Helper()
	f := &fakeHost{assigned: assigned, power: power, uri: "http://radio/", volume: "27", state: "STOPPED", zone: "uuid:z", pause: 50 * time.Millisecond}
	f.Server = httptest.NewServer(f)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		f.refusals++
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	switch r.URL.Path {
	case "/getZones":
		if f.failures > 0 {
			f.failures--
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		room := `<room name="A" udn="uuid:a" powerState="` + f.power + `"/>`
		if f.assigned {
			_, _ = io.WriteString(w, `<zoneConfig><zones><zone udn="`+f.zone+`">`+room+`</zone></zones></zoneConfig>`)
		} else {
			_, _ = io.WriteString(w, `<zoneConfig><unassignedRooms>`+room+`</unassignedRooms></zoneConfig>`)
		}
	case "/listDevices":
		_, _ = io.WriteString(w, `<devices><device udn="`+f.zone+`" location="`+f.URL+`/z.xml"/></devices>`)
	case "/connectRoomsToZone":
		f.assigned = true
	case "/dropRoomJob":
		f.assigned = false
		f.drops++
	case "/z.xml":
		_, _ = fmt.Fprintf(w, `<root><device><serviceList><service><serviceType>%s</serviceType><controlURL>/c</controlURL></service>`+
			`<service><serviceType>%s</serviceType><controlURL>/c</controlURL></service></serviceList></device></root>`,
			upnp.ServiceAVTransport, upnp.ServiceRenderingControl)
	case "/c":
		f.soap(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeHost) soap(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	arg := ""
	if m := soapArg.FindSubmatch(body); m != nil {
		arg = string(m[2])
	}
	_, action, _ := strings.Cut(strings.Trim(r.Header.Get("SOAPACTION"), `"`), "#")
	if action == f.fail {
		f.fail = ""
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if action == f.downAfter {
		f.down = true
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	out := ""
	switch action {
	case "EnterAutomaticStandby":
		f.standbys++
	case "GetTransportInfo":
		out = "<CurrentTransportState>" + f.state + "</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus><CurrentSpeed>1</CurrentSpeed>"
	case "GetMediaInfo":
		f.shown = f.shown || f.state == "PLAYING"
		out = "<NrTracks>0</NrTracks><MediaDuration></MediaDuration><CurrentURI>" + f.uri + "</CurrentURI><CurrentURIMetaData></CurrentURIMetaData>"
	case "GetVolume":
		out = "<CurrentVolume>" + f.volume + "</CurrentVolume>"
	case "SetVolume":
		f.volume = arg
	case "SetAVTransportURI":
		f.uri = arg
	case "Play":
		f.state = "PLAYING"
	case "Stop":
		f.state = "STOPPED"
	case "LeaveStandby":
		f.power = "ACTIVE"
	case "EnterManualStandby":
		f.power = "MANUAL_STANDBY"
	}
	_, _ = fmt.Fprintf(w, `<Envelope><Body><%[1]sResponse>%[2]s</%[1]sResponse></Body></Envelope>`, action, out)
}

func (f *fakeHost) String() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	uri := f.uri
	if u, err := url.Parse(uri); err == nil {
		uri = u.Path
	}
	return fmt.Sprintf("%s volume=%s %s power=%s assigned=%v drops=%d", uri, f.volume, f.state, f.power, f.assigned, f.drops)
}

// taken waits until the bridge has finished its takeover.
func (f *fakeHost) taken(t *testing.T, state string) {
	t.Helper()
	f.want(t, state)
	eventually(t, func() string {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.shown {
			return "the takeover does not end"
		}
		return ""
	})
	time.Sleep(20 * time.Millisecond) // for the answer to arrive
}

func (f *fakeHost) want(t *testing.T, state string) {
	t.Helper()
	eventually(t, func() string {
		if got := f.String(); got != state {
			return fmt.Sprintf("zone is %s, want %s", got, state)
		}
		return ""
	})
}

// eventually fails with the last complaint if there is still one after 20 s.
func eventually(t *testing.T, complaint func() string) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if last = complaint(); last == "" {
			return
		}
	}
	t.Fatal(last)
}

// session is a receiver of room A under the test's control.
type session chan sessionEvent

func (f *fakeHost) receiver(t *testing.T, kind string, volume int, owners *zoneOwners) session {
	t.Helper()
	u, err := url.Parse(f.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	pr, _ := io.Pipe()
	s := make(session)
	rcv := receiver{
		kind: kind, room: "A", source: stream.NewLive(pr, stream.CD, time.Second), events: s,
		wait: func() error { <-ctx.Done(); return nil },
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		log, o := slog.New(slog.DiscardHandler), playOptions{
			host: u.Hostname(), hostPort: port, room: "A", path: "/" + kind, volume: volume, formZone: true, advertise: "192.0.2.1",
			pause: f.pause, restore: time.Second,
		}
		keep := newKeeper(ctx, log, o, owners, f.dir)
		_ = runBridge(ctx, log, rcv, o, owners, keep)
		keep.wait()
	}()
	t.Cleanup(func() { cancel(); <-done; _ = pr.Close() })
	return s
}

// One room offered over AirPlay and Spotify: the second session waits, and
// the room gets back what it had before the first one, once.
func TestReceiversOfOneRoomShareTheZone(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		assigned bool
		power    string
		restored string
	}{
		{"room with a zone", true, "ACTIVE", "/ volume=27 STOPPED power=ACTIVE assigned=true drops=0"},
		{"room without a zone", false, "MANUAL_STANDBY", "/ volume=27 STOPPED power=MANUAL_STANDBY assigned=false drops=1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeHost(t, c.assigned, c.power)
			owners := newZoneOwners()
			air, spot := f.receiver(t, "airplay", 40, owners), f.receiver(t, "spotify", 50, owners)
			playing := func(kind string, volume int) string {
				return fmt.Sprintf("/%s volume=%d PLAYING power=ACTIVE assigned=true drops=0", kind, volume)
			}
			air <- sessionEvent{kind: sessionActive}
			f.want(t, playing("airplay", 40))
			spot <- sessionEvent{kind: sessionActive}
			spot <- sessionEvent{kind: sessionVolume, zoneVolume: 55} // taken once the event before is done
			f.want(t, playing("airplay", 40))
			air <- sessionEvent{kind: sessionInactive}
			f.want(t, playing("spotify", 55))
			spot <- sessionEvent{kind: sessionInactive}
			f.want(t, c.restored)
		})
	}
}

func TestTakeoverIsTriedAgainWhileTheSessionLasts(t *testing.T) {
	t.Parallel()
	f := newFakeHost(t, true, "ACTIVE")
	f.failures = 1
	air := f.receiver(t, "airplay", 40, newZoneOwners())
	air <- sessionEvent{kind: sessionActive}
	f.want(t, "/airplay volume=40 PLAYING power=ACTIVE assigned=true drops=0")
}

func TestSplitRoomsDropsRepeatedNames(t *testing.T) {
	t.Parallel()
	if got, want := splitRooms("Bad,Flur, Bad"), []string{"Bad", "Flur"}; !slices.Equal(got, want) {
		t.Errorf("splitRooms = %q, want %q", got, want)
	}
}
