// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

// Package announce gives Raumfeld speakers whose own Spotify Connect
// services share one mDNS name a name each.
//
// Measured 2026-12-28: three One S answered for the same instance and host
// name ("one-s"), each with its own port. The Spotify app then listed them
// alternately (owner's report); once each was also announced under a name
// of its own, with its address, port and unchanged TXT record, it listed
// all of them.
//
// The package queries mDNS, finds instance names claimed with more than
// one port, asks the speakers which of them serves which port, and
// announces the result through avahi-publish. It sends the speakers
// nothing but those queries.
package announce

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

var (
	service = []string{"_spotify-connect", "_tcp", "local"}
	group   = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
)

const (
	// listenTime is how long replies to a query are collected; measured,
	// every speaker had answered after 0.25 s.
	listenTime = 2 * time.Second
	// maxMisses is how many rounds in a row a speaker may be silent, in
	// mDNS and on its port, before its announcement is withdrawn.
	maxMisses = 2
	// forgetAfter is how many rounds in a row nobody may answer for a
	// shared name before it is forgotten.
	forgetAfter = 10
)

// Any device can answer an mDNS query, so what one round takes in and does
// is bounded. Where there is more than fits:
//   - names, ports and TXT records: a new one replaces a random one;
//   - one packet: its first maxPerPacket new entries count;
//   - queries: up to half go to shared names, picked at random, the rest to
//     new names in the order they come in;
//   - probes: ports, speakers and TXT records are tried in random order.
//
// So a speaker whose records are kept is found sooner or later. A flood of
// records in every round can still crowd it out.
const (
	maxNames     = 256 // instance names kept
	maxPorts     = 64  // ports kept per name
	maxTXTs      = 32  // TXT records kept per name
	maxPerPacket = 32  // names, ports and TXT records taken from one packet
	maxQueries   = 64  // names queried
	maxProbes    = 256 // getInfo requests to find new speakers
	probeTime    = 20 * time.Second
)

// Config describes the announcer.
type Config struct {
	Bin      string        // avahi-publish
	Interval time.Duration // between two rounds
	// Speakers returns the addresses of the devices the Raumfeld host
	// lists; only these are asked for a Spotify service.
	Speakers func(context.Context) ([]netip.Addr, error)
}

// claim collects what was answered for one instance name.
type claim struct {
	ports []uint16
	txts  [][]string
}

// publication is a running announcement.
type publication struct {
	room   string
	addr   netip.AddrPort
	path   string
	misses int
	stop   func()
	done   <-chan struct{} // closed when an avahi-publish process ended
}

type announcer struct {
	cfg     Config
	log     *slog.Logger
	browse  func(ctx context.Context, known []string) (map[string]*claim, error)
	info    func(ctx context.Context, addr netip.AddrPort, path string) (string, error)
	publish func(ctx context.Context, addr netip.AddrPort, txt []string) (func(), <-chan struct{}, error)

	// shared holds the instance names seen with several ports, with the
	// number of rounds since somebody last answered for them.
	shared map[string]int
	active map[netip.Addr]*publication
	// speakers is the host's last answer.
	speakers []netip.Addr
}

// Run announces until ctx ends. Failures of a round are logged and the
// next round tries again.
func Run(ctx context.Context, cfg Config, log *slog.Logger) {
	hc := &http.Client{Timeout: 3 * time.Second}
	a := &announcer{
		cfg: cfg, log: log, browse: browse,
		info: func(ctx context.Context, addr netip.AddrPort, path string) (string, error) {
			return getInfo(ctx, hc, addr, path)
		},
		publish: func(ctx context.Context, addr netip.AddrPort, txt []string) (func(), <-chan struct{}, error) {
			return avahiPublish(ctx, cfg.Bin, addr, txt)
		},
		shared: map[string]int{}, active: map[netip.Addr]*publication{},
	}
	defer a.close()
	t := time.NewTicker(cfg.Interval)
	defer t.Stop()
	for {
		if err := a.round(ctx); err != nil && ctx.Err() == nil {
			log.Warn("announce.round", slog.String("err", err.Error()))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *announcer) close() {
	for addr := range a.active {
		a.withdraw(addr, "shutdown")
	}
}

func (a *announcer) withdraw(addr netip.Addr, reason string) {
	p := a.active[addr]
	p.stop()
	delete(a.active, addr)
	a.log.Info("announce.withdrawn", slog.String("room", p.room), slog.String("addr", p.addr.String()), slog.String("reason", reason))
}

// round queries once, drops announcements that no longer hold and adds
// the missing ones.
func (a *announcer) round(ctx context.Context) error {
	claims, err := a.browse(ctx, a.known())
	if err != nil {
		return err
	}
	for name := range a.shared {
		a.shared[name]++
		if _, ok := claims[name]; ok {
			a.shared[name] = 0
		}
		if a.shared[name] >= forgetAfter {
			delete(a.shared, name)
		}
	}
	for name, c := range claims {
		if _, ok := a.shared[name]; !ok && len(c.ports) > 1 {
			a.shared[name] = 0
			a.log.Info("announce.shared_name", slog.String("name", name), slog.Int("ports", len(c.ports)))
		}
	}
	if len(a.shared) == 0 && len(a.active) == 0 {
		return nil
	}
	speakers, hostErr := a.cfg.Speakers(ctx)
	if hostErr != nil {
		// Whether their Spotify service works without the host is not
		// measured; it is asked below. Go on with the host's last answer.
		speakers = a.speakers
	}
	a.speakers = speakers
	a.check(ctx, claims, speakers)
	if ctx.Err() != nil {
		return ctx.Err()
	}

	type offer struct {
		port uint16
		txts [][]string
	}
	var offers []offer
	for name := range a.shared {
		c, ok := claims[name]
		if !ok {
			continue
		}
		for _, port := range c.ports {
			if !a.announced(port) {
				offers = append(offers, offer{port, c.txts})
			}
		}
	}
	shuffle(offers)
	pctx, cancel := context.WithTimeout(ctx, probeTime)
	defer cancel()
	p := &prober{ctx: pctx, left: maxProbes, silent: map[netip.Addr]bool{}}
	errs := []error{hostErr}
	for _, o := range offers {
		if p.spent() {
			a.log.Debug("announce.probes_spent", slog.Int("offers", len(offers)))
			break
		}
		// Another name may have led to the speaker behind the port by now.
		if !a.announced(o.port) {
			errs = append(errs, a.offer(ctx, p, speakers, o.port, o.txts))
		}
	}
	return errors.Join(errs...)
}

// known returns shared names to query first, at most half of maxQueries.
func (a *announcer) known() []string {
	names := slices.Collect(maps.Keys(a.shared))
	shuffle(names)
	return names[:min(len(names), maxQueries/2)]
}

// shuffle puts s in random order.
func shuffle[T any](s []T) {
	rand.Shuffle(len(s), func(i, j int) { s[i], s[j] = s[j], s[i] })
}

// prober bounds the requests that look for new speakers in one round.
type prober struct {
	ctx    context.Context
	left   int
	silent map[netip.Addr]bool // speakers that let a request time out
}

func (p *prober) spent() bool { return p.left <= 0 || p.ctx.Err() != nil }

// announced reports whether a speaker is announced with the port. Two
// speakers on the same port are not told apart here; the second one stays
// unannounced.
func (a *announcer) announced(port uint16) bool {
	for _, p := range a.active {
		if p.addr.Port() == port {
			return true
		}
	}
	return false
}

// check withdraws announcements whose process ended or whose speaker
// stopped answering. A port seen in mDNS counts only while the host still
// lists the address; otherwise the speaker itself is asked.
func (a *announcer) check(ctx context.Context, claims map[string]*claim, speakers []netip.Addr) {
	for addr, p := range a.active {
		select {
		case <-p.done:
			a.withdraw(addr, "avahi-publish ended")
			continue
		default:
		}
		seen := false
		for name := range a.shared {
			c, ok := claims[name]
			seen = seen || ok && slices.Contains(c.ports, p.addr.Port()) && slices.Contains(speakers, addr)
		}
		if !seen {
			_, err := a.info(ctx, p.addr, p.path)
			seen = err == nil
		}
		if ctx.Err() != nil {
			return
		}
		if seen {
			p.misses = 0
			continue
		}
		p.misses++
		if p.misses >= maxMisses {
			a.withdraw(addr, "no answer")
		}
	}
}

// offer finds the speaker behind port and announces it. ctx is the one the
// announcement lives in, p bounds the search. A TXT record that cannot be
// announced does not keep the next one from being tried.
func (a *announcer) offer(ctx context.Context, p *prober, speakers []netip.Addr, port uint16, txts [][]string) error {
	speakers, txts = slices.Clone(speakers), slices.Clone(txts)
	shuffle(speakers)
	shuffle(txts)
	var errs []error
	for _, ip := range speakers {
		addr := netip.AddrPortFrom(ip, port)
		rooms := map[string]string{} // path → the speaker's answer, "" for none
		for _, txt := range txts {
			path, ok := cpath(txt)
			if !ok || !printable(txt) {
				continue
			}
			room, asked := rooms[path]
			if !asked {
				if p.spent() {
					return errors.Join(errs...)
				}
				if p.silent[ip] {
					break
				}
				p.left--
				var err error
				if room, err = a.info(p.ctx, addr, path); err != nil { //nolint:contextcheck // p.ctx is ctx with a deadline
					a.log.Debug("announce.probe", slog.String("addr", addr.String()), slog.String("err", err.Error()))
					if ne := net.Error(nil); errors.As(err, &ne) && ne.Timeout() {
						p.silent[ip] = true
						break
					}
					if oe := (*net.OpError)(nil); errors.As(err, &oe) && oe.Op == "dial" {
						break // nothing listens there, whatever the path
					}
				}
				rooms[path] = room
			}
			if room == "" {
				continue
			}
			if _, ok := a.active[ip]; ok {
				a.withdraw(ip, "port changed")
			}
			stop, done, err := a.publish(ctx, addr, txt)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			a.active[ip] = &publication{room: room, addr: addr, path: path, stop: stop, done: done}
			a.log.Info("announce.published", slog.String("room", room), slog.String("addr", addr.String()))
			return nil
		}
	}
	return errors.Join(errs...)
}

// printable reports whether the TXT strings are free of control
// characters; those cannot all be passed to avahi-publish.
func printable(txt []string) bool {
	return !slices.ContainsFunc(txt, func(s string) bool { return strings.ContainsFunc(s, unicode.IsControl) })
}

// cpath returns the CPath entry of a TXT record.
func cpath(txt []string) (string, bool) {
	for _, s := range txt {
		if k, v, ok := strings.Cut(s, "="); ok && strings.EqualFold(k, "CPath") && strings.HasPrefix(v, "/") {
			return v, true
		}
	}
	return "", false
}

// getInfo reads the name a Spotify Connect service presents to the app.
func getInfo(ctx context.Context, hc *http.Client, addr netip.AddrPort, path string) (string, error) {
	u := url.URL{Scheme: "http", Host: addr.String(), Path: path, RawQuery: "action=getInfo"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), http.NoBody)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("announce: getInfo: HTTP %d", resp.StatusCode)
	}
	var info struct {
		RemoteName string `json:"remoteName"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&info); err != nil {
		return "", fmt.Errorf("announce: getInfo: %w", err)
	}
	if info.RemoteName == "" {
		return "", errors.New("announce: getInfo: no remoteName")
	}
	return info.RemoteName, nil
}

// browse asks for the Spotify Connect services and collects who claims
// which instance name. It queries from port 5353, next to avahi-daemon:
// measured 2026-12-28, the speakers' replies did not arrive at a query
// from another port. The names in known are queried at once, others when
// somebody answers for them.
func browse(ctx context.Context, known []string) (map[string]*claim, error) {
	conn, err := net.ListenMulticastUDP("udp4", nil, group)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(time.Now().Add(listenTime)); err != nil {
		return nil, err
	}
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	if _, err := conn.WriteToUDP(buildQuery(question{service, typePTR}), group); err != nil {
		return nil, err
	}
	claims := map[string]*claim{}
	asked := map[string]bool{}
	ask := func(names []string) {
		for _, name := range names {
			labels := append([]string{name}, service...)
			if _, err := conn.WriteToUDP(buildQuery(question{labels, typeSRV}, question{labels, typeTXT}), group); err != nil {
				return // keep the answers already here; a closed socket ends the loop below
			}
		}
	}
	ask(unasked(asked, known))
	buf := make([]byte, 9000)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ne := net.Error(nil); errors.As(err, &ne) && ne.Timeout() {
				return claims, nil
			}
			return nil, err
		}
		recs, err := parseResponse(buf[:n])
		if err != nil {
			continue // someone else's broken packet
		}
		ask(unasked(asked, collect(claims, recs)))
	}
}

// unasked returns those of names not queried yet in this round, as long as
// maxQueries allows, and records them in asked.
func unasked(asked map[string]bool, names []string) []string {
	var out []string
	for _, name := range names {
		if !asked[name] && len(asked) < maxQueries {
			asked[name] = true
			out = append(out, name)
		}
	}
	return out
}

// collect adds a packet's records to claims, within the limits above, and
// returns the names it kept, each once.
func collect(claims map[string]*claim, recs []record) []string {
	var names []string
	left := maxPerPacket
	for _, r := range recs {
		if left <= 0 {
			break
		}
		labels := r.labels
		if r.typ == typePTR {
			labels = r.target
		}
		name, ok := instanceOf(labels)
		if !ok {
			continue
		}
		c := claims[name]
		if c == nil {
			if len(claims) >= maxNames {
				dropOne(claims)
			}
			c = &claim{}
			claims[name] = c
			left--
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
		switch r.typ {
		case typeSRV:
			if !slices.Contains(c.ports, r.port) {
				c.ports = keep(c.ports, r.port, maxPorts)
				left--
			}
		case typeTXT:
			if !slices.ContainsFunc(c.txts, func(t []string) bool { return slices.Equal(t, r.txt) }) {
				c.txts = keep(c.txts, r.txt, maxTXTs)
				left--
			}
		}
	}
	return names
}

// keep adds v to s, in place of a random element once s holds most.
func keep[T any](s []T, v T, most int) []T {
	if len(s) < most {
		return append(s, v)
	}
	s[rand.IntN(len(s))] = v //nolint:gosec // spreads load, protects no secret
	return s
}

// dropOne removes a random name.
func dropOne(claims map[string]*claim) {
	n := rand.IntN(len(claims)) //nolint:gosec // as in keep
	for name := range claims {
		if n == 0 {
			delete(claims, name)
			return
		}
		n--
	}
}

// avahiPublish announces addr under a name made from its IP address: one
// process for the address record, one for the service.
func avahiPublish(ctx context.Context, bin string, addr netip.AddrPort, txt []string) (stop func(), done <-chan struct{}, err error) {
	name := "raumfeld-spotify-" + strings.ReplaceAll(addr.Addr().String(), ".", "-")
	fqdn := name + ".local"
	ctx, cancel := context.WithCancel(ctx)
	ended := make(chan struct{}, 2)
	var procs []chan struct{}
	stop = func() {
		cancel()
		for _, p := range procs {
			<-p
		}
	}
	for _, args := range [][]string{
		{"-a", "-R", "--", fqdn, addr.Addr().String()},
		append([]string{"-s", "-H", fqdn, "--", name, "_spotify-connect._tcp", strconv.Itoa(int(addr.Port()))}, txt...),
	} {
		cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // the binary is the operator's flag; no shell
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 2 * time.Second
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			stop()
			return nil, nil, fmt.Errorf("announce: %w", err)
		}
		exited := make(chan struct{})
		procs = append(procs, exited)
		go func() {
			err := cmd.Wait()
			if ctx.Err() == nil {
				slog.Warn("announce.avahi_publish", slog.Any("err", err), slog.String("output", strings.TrimSpace(out.String())))
			}
			ended <- struct{}{}
			close(exited)
		}()
	}
	first := make(chan struct{})
	go func() {
		<-ended
		close(first)
	}()
	return stop, first, nil
}
