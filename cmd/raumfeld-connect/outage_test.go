// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/SukramJ/go-raumfeld-connect/internal/airplay"
	"github.com/SukramJ/go-raumfeld-connect/internal/host"
	"github.com/SukramJ/go-raumfeld-connect/internal/spotify"
)

const (
	playingA  = "/airplay volume=40 PLAYING power=ACTIVE assigned=true drops=0"
	asBefore  = "/ volume=27 STOPPED power=ACTIVE assigned=true drops=0"
	asleepOut = "/ volume=27 STOPPED power=MANUAL_STANDBY assigned=false drops=1"
)

func (f *fakeHost) change(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// stays fails if the room leaves state within half a second.
func (f *fakeHost) stays(t *testing.T, state string) {
	t.Helper()
	for end := time.Now().Add(500 * time.Millisecond); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if got := f.String(); got != state {
			t.Fatalf("zone is %s, want it to stay %s", got, state)
		}
	}
}

// The host or the speaker goes and returns while a room plays: the room
// plays again, and has its former state back in the end.
func TestRoomPlaysAgainAfterAnOutage(t *testing.T) {
	t.Parallel()
	for name, after := range map[string]func(*fakeHost){
		"the zone has stopped":           func(f *fakeHost) { f.state = "STOPPED" },
		"the zone has no source":         func(f *fakeHost) { f.state, f.uri = "STOPPED", "" },
		"the zone has its former source": func(f *fakeHost) { f.state, f.uri = "STOPPED", "http://radio/" },
		"the zone is another one":        func(f *fakeHost) { f.state, f.uri, f.zone = "STOPPED", "", "uuid:new" },
		"the stream never comes up":      func(f *fakeHost) { f.state = "TRANSITIONING" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeHost(t, true, "ACTIVE")
			air := f.receiver(t, "airplay", 40, newZoneOwners())
			air <- sessionEvent{kind: sessionActive}
			f.taken(t, playingA)
			f.change(func() { f.down = true })
			f.refused(t)
			f.change(func() { after(f); f.down = false })
			f.want(t, playingA)
			air <- sessionEvent{kind: sessionInactive}
			f.want(t, asBefore)
		})
	}
}

// refused waits until the bridge has met the outage.
func (f *fakeHost) refused(t *testing.T) {
	t.Helper()
	f.change(func() { f.refusals = 0 })
	eventually(t, func() string {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.refusals == 0 {
			return "nobody asked during the outage"
		}
		return ""
	})
}

// A stop or another source chosen in the app is the user's: the bridge
// does not take the room again, and does not overwrite the other source.
func TestTheAppWins(t *testing.T) {
	t.Parallel()
	t.Run("stop", func(t *testing.T) {
		t.Parallel()
		f := newFakeHost(t, true, "ACTIVE")
		air := f.receiver(t, "airplay", 40, newZoneOwners())
		air <- sessionEvent{kind: sessionActive}
		f.taken(t, playingA)
		f.change(func() { f.state = "STOPPED" })
		f.stays(t, strings.Replace(playingA, "PLAYING", "STOPPED", 1))
		air <- sessionEvent{kind: sessionInactive}
		f.want(t, asBefore)
	})
	const radio = "/other volume=15 PLAYING power=ACTIVE assigned=true drops=0"
	for name, outage := range map[string]bool{"another source": false, "another source during an outage": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakeHost(t, true, "ACTIVE")
			owners := newZoneOwners()
			air, spot := f.receiver(t, "airplay", 40, owners), f.receiver(t, "spotify", 50, owners)
			air <- sessionEvent{kind: sessionActive}
			f.taken(t, playingA)
			spot <- sessionEvent{kind: sessionActive}                 // waits for the room
			spot <- sessionEvent{kind: sessionVolume, zoneVolume: 55} // taken once it waits
			if outage {
				f.change(func() { f.down = true })
				f.refused(t)
			}
			f.change(func() { f.uri, f.volume, f.state, f.down = "http://radio/other", "15", "PLAYING", false })
			f.stays(t, radio)
			air <- sessionEvent{kind: sessionInactive}
			f.stays(t, radio)
			spot <- sessionEvent{kind: sessionInactive}
			f.stays(t, radio)
		})
	}
	t.Run("another source just before the end", func(t *testing.T) {
		t.Parallel()
		f := newFakeHost(t, true, "ACTIVE")
		f.pause = time.Hour // the bridge does not look by itself
		air := f.receiver(t, "airplay", 40, newZoneOwners())
		air <- sessionEvent{kind: sessionActive}
		f.taken(t, playingA)
		f.change(func() { f.uri, f.volume = "http://radio/other", "15" })
		air <- sessionEvent{kind: sessionInactive}
		f.stays(t, radio)
	})
}

// A room that cannot be put back gets its state once it answers again.
func TestRoomIsPutBackAfterAnOutage(t *testing.T) {
	t.Parallel()
	f := newFakeHost(t, false, "MANUAL_STANDBY")
	air := f.receiver(t, "airplay", 40, newZoneOwners())
	air <- sessionEvent{kind: sessionActive}
	f.taken(t, playingA)
	f.change(func() { f.down = true })
	air <- sessionEvent{kind: sessionInactive}
	f.refused(t)
	time.Sleep(100 * time.Millisecond)
	f.change(func() { f.down = false })
	f.want(t, asleepOut)
}

// The next session comes before the room could be put back: it ends in the
// state from before the first one.
func TestNextSessionInheritsTheFormerState(t *testing.T) {
	t.Parallel()
	f := newFakeHost(t, false, "MANUAL_STANDBY")
	air := f.receiver(t, "airplay", 40, newZoneOwners())
	air <- sessionEvent{kind: sessionActive}
	f.taken(t, playingA)
	f.change(func() { f.down = true })
	air <- sessionEvent{kind: sessionInactive}
	air <- sessionEvent{kind: sessionActive}
	f.refused(t)
	f.change(func() { f.down, f.state = false, "STOPPED" })
	// The keeper may have put the room back just before the session took it.
	startsWith := func(want string) {
		t.Helper()
		eventually(t, func() string {
			if got := f.String(); !strings.HasPrefix(got, want) {
				return got
			}
			return ""
		})
	}
	startsWith("/airplay volume=40 PLAYING power=ACTIVE assigned=true")
	air <- sessionEvent{kind: sessionInactive}
	startsWith("/ volume=27 STOPPED power=MANUAL_STANDBY assigned=false")
}

// The process ends hard while a room plays; the next one puts it back.
func TestRoomIsPutBackAfterACrash(t *testing.T) {
	t.Parallel()
	crash := func(t *testing.T) *fakeHost {
		t.Helper()
		f := newFakeHost(t, false, "MANUAL_STANDBY")
		f.dir = t.TempDir()
		t.Run("first process", func(t *testing.T) {
			air := f.receiver(t, "airplay", 40, newZoneOwners())
			air <- sessionEvent{kind: sessionActive}
			f.taken(t, playingA)
			f.change(func() { f.down = true }) // nothing is put back at its end
		})
		files, err := filepath.Glob(filepath.Join(f.dir, "*"))
		if err != nil || len(files) != 1 {
			t.Fatalf("files %q, %v; want one", files, err)
		}
		if fi, err := os.Stat(files[0]); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
			t.Errorf("mode %v, %v; want 0600", fi.Mode(), err)
		}
		f.change(func() { f.down = false })
		return f
	}
	gone := func(t *testing.T, f *fakeHost) {
		t.Helper()
		eventually(t, func() string {
			if files, _ := filepath.Glob(filepath.Join(f.dir, "*")); len(files) > 0 {
				return fmt.Sprintf("files left: %q", files)
			}
			return ""
		})
	}
	t.Run("at the next start", func(t *testing.T) {
		t.Parallel()
		f := crash(t)
		f.receiver(t, "airplay", 40, newZoneOwners())
		f.want(t, asleepOut)
		gone(t, f)
	})
	t.Run("after another source was chosen", func(t *testing.T) {
		t.Parallel()
		f := crash(t)
		f.change(func() { f.uri = "http://radio/other" })
		f.receiver(t, "airplay", 40, newZoneOwners())
		gone(t, f)
		f.stays(t, "/other volume=40 PLAYING power=ACTIVE assigned=true drops=0")
	})
	t.Run("without a file the bridge's address is not the original", func(t *testing.T) {
		t.Parallel()
		f := newFakeHost(t, true, "ACTIVE")
		f.uri, f.volume = "http://192.0.2.1:0/spotify", "35"
		air := f.receiver(t, "airplay", 40, newZoneOwners())
		air <- sessionEvent{kind: sessionActive}
		f.want(t, playingA)
		air <- sessionEvent{kind: sessionInactive}
		f.want(t, " volume=35 STOPPED power=ACTIVE assigned=true drops=0")
	})
	t.Run("a file that cannot be written does not end the session", func(t *testing.T) {
		t.Parallel()
		f := newFakeHost(t, true, "ACTIVE")
		f.dir = filepath.Join(t.TempDir(), "missing")
		air := f.receiver(t, "airplay", 40, newZoneOwners())
		air <- sessionEvent{kind: sessionActive}
		f.want(t, playingA)
		air <- sessionEvent{kind: sessionInactive}
		f.want(t, asBefore)
	})
	t.Run("a damaged file does not keep the bridge from starting", func(t *testing.T) {
		t.Parallel()
		f := newFakeHost(t, true, "ACTIVE")
		f.dir = t.TempDir()
		if err := os.WriteFile(filepath.Join(f.dir, "room-x.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		air := f.receiver(t, "airplay", 40, newZoneOwners())
		air <- sessionEvent{kind: sessionActive}
		f.want(t, playingA)
	})
}

// One failed answer in a takeover: it is tried again, and the room is put
// into and taken out of a zone of its own all the same.
func TestTakeoverIsTriedAgainAfterAnyStep(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"GetMediaInfo", "GetVolume", "SetVolume", "SetAVTransportURI", "Play", "GetTransportInfo"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			f := newFakeHost(t, false, "MANUAL_STANDBY")
			f.fail = action
			air := f.receiver(t, "airplay", 40, newZoneOwners())
			air <- sessionEvent{kind: sessionActive}
			eventually(t, func() string {
				if got := f.String(); !strings.HasPrefix(got, "/airplay volume=40 PLAYING power=ACTIVE assigned=true") {
					return got
				}
				return ""
			})
			air <- sessionEvent{kind: sessionInactive}
			eventually(t, func() string {
				if got := f.String(); !strings.HasPrefix(got, "/ volume=27 STOPPED power=MANUAL_STANDBY assigned=false") {
					return got
				}
				return ""
			})
		})
	}
}

// The room of a waiting receiver gets a zone of its own in the app.
func TestWaitingReceiverFollowsItsRoom(t *testing.T) {
	t.Parallel()
	f := newFakeHost(t, true, "ACTIVE")
	owners := newZoneOwners()
	owners.acquire("uuid:z", "x")
	air := f.receiver(t, "airplay", 40, owners)
	air <- sessionEvent{kind: sessionActive}
	f.stays(t, asBefore)
	f.change(func() { f.zone = "uuid:own" })
	f.want(t, playingA)
	if owners.handOff("uuid:z", "x", &handoff{}) {
		t.Error("the former zone was handed to a receiver that plays elsewhere")
	}
}

// Volumes that come while the bridge is busy are merged; the newest counts
// and everything else keeps its order.
func TestVolumesAreMerged(t *testing.T) {
	t.Parallel()
	in := make(chan sessionEvent)
	out := mergeVolumes(t.Context(), in)
	in <- sessionEvent{kind: sessionActive}
	for v := range 20 {
		in <- sessionEvent{kind: sessionVolume, zoneVolume: v}
	}
	in <- sessionEvent{kind: sessionInactive}
	var got []sessionEvent
	for len(got) < 3 {
		got = append(got, <-out)
	}
	want := []sessionEvent{{kind: sessionActive}, {kind: sessionVolume, zoneVolume: 19}, {kind: sessionInactive}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("events %v, want %v", got, want)
	}
}

func TestTakenStreamPortIsAnError(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err = runBridges(ctx, slog.New(slog.DiscardHandler), bridgeConfig{
		airplayRooms: []string{"A"}, airplay: airplay.Config{Bin: "/nonexistent/shairport-sync"},
	}, playOptions{host: "127.0.0.1", port: port})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprint(port)) {
		t.Errorf("runBridges = %v, want an error that names port %d", err, port)
	}
}

// A receiver program that is missing does not stop the other rooms.
func TestMissingProgramDoesNotStopTheOthers(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the fake shairport-sync is a shell script")
	}
	bin := filepath.Join(t.TempDir(), "shairport-sync")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	log, port := &logBuffer{}, freePort(t)
	res := make(chan error, 1)
	go func() {
		res <- runBridges(ctx, slog.New(slog.NewTextHandler(log, nil)), bridgeConfig{
			airplayRooms: []string{"Bad"}, airplay: airplay.Config{Bin: bin, Port: 7000, Buffer: time.Second},
			spotifyRooms: []string{"Flur"}, spotify: spotify.Config{Bin: bin + "-missing", Buffer: time.Second, ActiveTimeout: time.Second},
		}, playOptions{host: "127.0.0.1", port: port, volume: -1})
	}()
	select {
	case err := <-res:
		if strings.Contains(err.Error(), "address already in use") {
			t.Skip("another test has the port:", err)
		}
		t.Fatalf("runBridges = %v, want it to go on", err)
	case <-time.After(2 * time.Second):
	}
	if out := log.String(); !strings.Contains(out, "room=Flur") || !strings.Contains(out, "spotify.restart") {
		t.Errorf("no restart of the room in the log:\n%s", out)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/spotify/0.wav", port), http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("stream of the missing receiver: %s, want 503", resp.Status)
	}
	cancel()
	if err := result(t, res); err != nil {
		t.Errorf("runBridges = %v after the end was asked for", err)
	}
}

// The announcer asks the host every 30 s; it does so in one session.
func TestSpeakersKeepsItsSession(t *testing.T) {
	t.Parallel()
	redirects := 0
	srv := newSessionHost(t, &redirects)
	c, err := host.New(srv, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	speakers := speakerAddrs(c)
	for range 3 {
		if _, err := speakers(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if redirects != 1 {
		t.Errorf("%d sessions opened, want 1", redirects)
	}
}

func TestBridgingNeedsAHost(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		host     string
		tone     string
		bridging bool
		ok       bool
	}{{"", "", true, false}, {"", "Bad", false, false}, {"", "", false, true}, {"192.0.2.1", "", true, true}, {"192.0.2.1", "Bad", true, false}} {
		if err := checkFlags(c.host, c.tone, c.bridging); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

// newSessionHost answers 307 to a request without a session, and counts.
func newSessionHost(t *testing.T, redirects *int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/listDevices" {
			*redirects++
			http.Redirect(w, r, "/session/listDevices", http.StatusTemporaryRedirect)
			return
		}
		_, _ = io.WriteString(w, `<devices/>`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Putting back breaks off after the source: the next process does the rest.
func TestHalfRestoredRoomIsFinishedByTheNextProcess(t *testing.T) {
	f := newFakeHost(t, false, "MANUAL_STANDBY")
	f.dir = t.TempDir()
	t.Run("first process", func(t *testing.T) {
		air := f.receiver(t, "airplay", 40, newZoneOwners())
		air <- sessionEvent{kind: sessionActive}
		f.taken(t, playingA)
		f.change(func() { f.downAfter = "Stop" })
	})
	f.change(func() {
		if !f.down || f.uri != "http://radio/" {
			t.Errorf("down=%v uri=%s, want the source put back and no more", f.down, f.uri)
		}
		f.down, f.downAfter = false, ""
	})
	f.receiver(t, "airplay", 40, newZoneOwners())
	f.want(t, asleepOut)
}

// Standby takes seconds to show. A session right after another must not take
// the room for one that was awake.
func TestStandbyIsKeptOverTwoSessions(t *testing.T) {
	t.Parallel()
	f := newFakeHost(t, true, "AUTOMATIC_STANDBY")
	air := f.receiver(t, "airplay", 40, newZoneOwners())
	for n := 1; n <= 2; n++ {
		air <- sessionEvent{kind: sessionActive}
		f.want(t, strings.Replace(playingA, "power=ACTIVE", "power="+f.powerNow(), 1))
		f.change(func() { f.power = "ACTIVE" }) // it wakes on Play, and stays so for a while
		air <- sessionEvent{kind: sessionInactive}
		eventually(t, func() string {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.standbys != n {
				return fmt.Sprintf("%d times to standby, want %d", f.standbys, n)
			}
			return ""
		})
	}
}

func (f *fakeHost) powerNow() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.power
}
