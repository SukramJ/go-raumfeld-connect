// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package announce

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	ipA = netip.MustParseAddr("192.0.2.66")
	ipB = netip.MustParseAddr("192.0.2.67")
	txt = []string{"CPath=/zc", "VERSION=1.0", "Stack=SP"}
)

// bench runs an announcer on fakes: services maps the address a speaker
// answers getInfo on to its name.
type bench struct {
	*announcer
	services map[netip.AddrPort]string
	claims   map[string]*claim
	running  map[netip.AddrPort]chan struct{}
	started  int
	speakers []netip.Addr
}

func newBench(services map[netip.AddrPort]string, claims map[string]*claim) *bench {
	b := &bench{services: services, claims: claims, running: map[netip.AddrPort]chan struct{}{}, speakers: []netip.Addr{ipA, ipB}}
	b.announcer = &announcer{
		cfg: Config{Speakers: func(context.Context) ([]netip.Addr, error) { return b.speakers, nil }},
		log: slog.New(slog.DiscardHandler), shared: map[string]int{}, active: map[netip.Addr]*publication{},
		browse: func(context.Context, []string) (map[string]*claim, error) { return b.claims, nil },
		info: func(_ context.Context, addr netip.AddrPort, path string) (string, error) {
			if name, ok := b.services[addr]; ok && path == "/zc" {
				return name, nil
			}
			return "", errors.New("refused")
		},
		publish: func(_ context.Context, addr netip.AddrPort, got []string) (func(), <-chan struct{}, error) {
			if !slices.Equal(got, txt) {
				return nil, nil, errors.New("TXT record changed")
			}
			done := make(chan struct{})
			b.running[addr] = done
			b.started++
			return func() { delete(b.running, addr) }, done, nil
		},
	}
	return b
}

func (b *bench) step(t *testing.T, want ...netip.AddrPort) {
	t.Helper()
	if err := b.round(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := make([]netip.AddrPort, 0, len(b.running))
	for a := range b.running {
		got = append(got, a)
	}
	slices.SortFunc(got, netip.AddrPort.Compare)
	if !slices.Equal(got, want) {
		t.Fatalf("announced %v, want %v", got, want)
	}
}

func oneS(ports ...uint16) map[string]*claim {
	return map[string]*claim{"one-s": {ports: ports, txts: [][]string{txt}}}
}

func TestSharedNameIsAnnouncedPerSpeaker(t *testing.T) {
	t.Parallel()
	a, a2, bb := netip.AddrPortFrom(ipA, 1001), netip.AddrPortFrom(ipA, 1003), netip.AddrPortFrom(ipB, 1002)
	b := newBench(map[netip.AddrPort]string{a: "Terrasse", bb: "Bad"}, oneS(1001))

	b.step(t) // one speaker alone owns the name: nothing to do
	b.claims = oneS(1001, 1002)
	b.step(t, a, bb)
	b.claims = oneS(1002) // silent in mDNS, still serving
	b.step(t, a, bb)
	b.step(t, a, bb)
	b.step(t, a, bb)

	delete(b.services, a) // restarted: another port
	b.services[a2] = "Terrasse"
	b.claims = oneS(1002, 1003)
	b.step(t, a2, bb)

	delete(b.services, bb) // switched off
	b.claims = oneS(1003)
	b.step(t, a2, bb)
	b.step(t, a2)

	n := b.started
	close(b.running[a2]) // avahi-publish ended: announced anew in the same round
	b.step(t, a2)
	if b.started != n+1 {
		t.Errorf("announcement started %d times after its process ended, want 1", b.started-n)
	}

	b.close()
	if len(b.running) != 0 {
		t.Errorf("still announced after close: %v", b.running)
	}
}

func TestSpeakerWithNewAddress(t *testing.T) {
	t.Parallel()
	ipC := netip.MustParseAddr("192.0.2.69")
	a, bb, c := netip.AddrPortFrom(ipA, 1001), netip.AddrPortFrom(ipB, 1002), netip.AddrPortFrom(ipC, 1001)
	b := newBench(map[netip.AddrPort]string{a: "Terrasse", bb: "Bad"}, oneS(1001, 1002))
	b.step(t, a, bb)
	delete(b.services, a)
	b.services[c] = "Terrasse"
	b.speakers = []netip.Addr{ipB, ipC}
	b.step(t, a, bb)
	b.step(t, bb, c)
}

func TestOtherDevicesAreNotAnnounced(t *testing.T) {
	t.Parallel()
	b := newBench(nil, map[string]*claim{
		"SpotifyConnect": {ports: []uint16{4070, 4071}, txts: [][]string{txt}},
		"no-path":        {ports: []uint16{1, 2}, txts: [][]string{{"VERSION=1.0"}}},
	})
	b.step(t)
}

// packet builds a response as the One S send it: PTR with compressed SRV
// and TXT names.
func packet(ttl byte) []byte {
	t := string([]byte{0, 0, 0, ttl})
	return []byte("\x00\x00\x84\x00\x00\x00\x00\x01\x00\x00\x00\x03" +
		"\x10_spotify-connect\x04_tcp\x05local\x00" + // at 12
		"\x00\x0C\x00\x01" + t + "\x00\x08\x05one-s\xC0\x0C" + // PTR, its target at 51
		"\xC0\x33\x00\x21\x80\x01" + t + "\x00\x08\x00\x00\x00\x00\xE0\x0E\xC0\x33" + // SRV, port 57358
		"\xC0\x33\x00\x10\x80\x01" + t + "\x00\x16\x09CPath=/zc\x0BVERSION=1.0" + // TXT
		"\xC0\x33\x00\x01\x80\x01" + t + "\x00\x04\xC0\x00\x02\x42") // A, ignored
}

func TestParseResponse(t *testing.T) {
	t.Parallel()
	recs, err := parseResponse(packet(120))
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]*claim{}
	collect(claims, recs)
	collect(claims, recs) // repeated replies add nothing
	c := claims["one-s"]
	if len(claims) != 1 || c == nil || !slices.Equal(c.ports, []uint16{57358}) ||
		len(c.txts) != 1 || !slices.Equal(c.txts[0], []string{"CPath=/zc", "VERSION=1.0"}) {
		t.Fatalf("claims = %+v", claims)
	}
	if recs, err := parseResponse(packet(0)); err != nil || len(recs) != 0 {
		t.Errorf("goodbye: %v, %v; want no records", recs, err)
	}
	q := buildQuery(question{service, typePTR})
	if recs, err := parseResponse(q); err != nil || recs != nil {
		t.Errorf("query: %v, %v; want nothing", recs, err)
	}
	if labels, next, err := readName(q, 12); err != nil || !slices.Equal(labels, service) || next != len(q)-4 {
		t.Errorf("query name = %q, %d, %v", labels, next, err)
	}
}

func FuzzParseResponse(f *testing.F) {
	f.Add(packet(120))
	f.Add([]byte{0, 0, 0x84, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0xC0, 12}) // pointer to itself
	full := packet(120)
	for i := range full {
		f.Add(full[:i])
	}
	f.Fuzz(func(_ *testing.T, b []byte) { _, _ = parseResponse(b) })
}

func TestGetInfo(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("action") != "getInfo" || r.URL.Path == "/404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"remoteName":"Bad"}`))
		case r.URL.Path == "/zc":
			_, _ = w.Write([]byte(`{"status":101,"statusString":"OK","remoteName":"Bad"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	addr := netip.MustParseAddrPort(strings.TrimPrefix(srv.URL, "http://"))
	if name, err := getInfo(t.Context(), srv.Client(), addr, "/zc"); err != nil || name != "Bad" {
		t.Errorf("getInfo = %q, %v", name, err)
	}
	for _, path := range []string{"/404", "/nameless"} {
		if name, err := getInfo(t.Context(), srv.Client(), addr, path); err == nil {
			t.Errorf("getInfo(%s) = %q, want an error", path, name)
		}
	}
}

func TestAvahiPublish(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the fake avahi-publish is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "avahi-publish")
	script := "#!/bin/sh\necho \"$@\" > \"$0.tmp$1\" && mv \"$0.tmp$1\" \"$0$1\"\n[ -e \"$0.fail\" ] && exit 1\nexec sleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // the fake must be executable
		t.Fatal(err)
	}
	stop, done, err := avahiPublish(t.Context(), bin, netip.AddrPortFrom(ipA, 1001), txt)
	if err != nil {
		t.Fatal(err)
	}
	for suffix, want := range map[string]string{
		"-a": "-a -R -- raumfeld-spotify-192-0-2-66.local 192.0.2.66",
		"-s": "-s -H raumfeld-spotify-192-0-2-66.local -- raumfeld-spotify-192-0-2-66 _spotify-connect._tcp 1001 CPath=/zc VERSION=1.0 Stack=SP",
	} {
		var got []byte
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if got, err = os.ReadFile(bin + suffix); err == nil { //nolint:gosec // path under t.TempDir
				break
			}
		}
		if strings.TrimSpace(string(got)) != want {
			t.Errorf("args = %q (%v), want %q", got, err, want)
		}
	}
	select {
	case <-done:
		t.Error("done closed while avahi-publish runs")
	default:
	}
	stop()

	if err := os.WriteFile(bin+".fail", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stop, done, err = avahiPublish(t.Context(), bin, netip.AddrPortFrom(ipA, 1001), txt)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("done not closed after avahi-publish failed")
	}
	stop()
}

// While the host does not answer, announcements that ended are made again.
func TestAnnouncementsAreKeptWithoutTheHost(t *testing.T) {
	t.Parallel()
	a, bb := netip.AddrPortFrom(ipA, 1001), netip.AddrPortFrom(ipB, 1002)
	b := newBench(map[netip.AddrPort]string{a: "Terrasse", bb: "Bad"}, oneS(1001, 1002))
	b.step(t, a, bb)
	b.cfg.Speakers = func(context.Context) ([]netip.Addr, error) { return nil, errors.New("no route to host") }
	close(b.running[a]) // avahi-daemon was restarted
	if err := b.round(t.Context()); err == nil {
		t.Error("the host's silence is not reported")
	}
	if len(b.running) != 2 || b.started != 3 {
		t.Errorf("%d announcements, %d started; want 2 and 3", len(b.running), b.started)
	}
}
