// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package announce

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"testing"
)

// crowd is a claim of one-s with n foreign ports and m foreign TXT records
// in front of the genuine ones.
func crowd(n, m int, ports ...uint16) map[string]*claim {
	c := &claim{}
	for i := range n {
		c.ports = append(c.ports, uint16(20000+i)) //nolint:gosec // small
	}
	for i := range m {
		c.txts = append(c.txts, []string{fmt.Sprintf("CPath=/%d", i)})
	}
	c.ports = append(c.ports, ports...)
	c.txts = append(c.txts, txt)
	return map[string]*claim{"one-s": c}
}

func countProbes(b *bench) *int {
	n := new(int)
	info := b.info
	b.info = func(ctx context.Context, addr netip.AddrPort, path string) (string, error) {
		*n++
		return info(ctx, addr, path)
	}
	return n
}

func TestRoundProbesABoundedNumber(t *testing.T) {
	t.Parallel()
	b := newBench(nil, crowd(200, 100))
	n := countProbes(b)
	b.step(t)
	if *n == 0 || *n > 300 {
		t.Errorf("%d probes in one round, want 1..300", *n)
	}
}

func TestRoundStopsProbingWithItsContext(t *testing.T) {
	t.Parallel()
	b := newBench(nil, crowd(5, 5))
	ctx, cancel := context.WithCancel(t.Context())
	n := 0
	b.info = func(context.Context, netip.AddrPort, string) (string, error) {
		n++
		cancel()
		return "", ctx.Err()
	}
	_ = b.round(ctx)
	if n != 1 {
		t.Errorf("%d probes, want none after the first one ended ctx", n)
	}
}

func TestSpeakersAreFoundAmongForeignRecords(t *testing.T) {
	t.Parallel()
	a, bb := netip.AddrPortFrom(ipA, 1001), netip.AddrPortFrom(ipB, 1002)
	b := newBench(map[netip.AddrPort]string{a: "Terrasse", bb: "Bad"}, crowd(60, 30, 1001, 1002))
	n := countProbes(b)
	rounds := 0
	for ; len(b.running) < 2 && rounds < 200; rounds++ {
		before := *n
		if err := b.round(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := *n - before; got > 300 {
			t.Fatalf("%d probes in one round, want at most 300", got)
		}
	}
	b.step(t, a, bb)
	t.Logf("found after %d rounds", rounds)
}

func TestUnusableTXTDoesNotHideTheNextOne(t *testing.T) {
	t.Parallel()
	a, bb := netip.AddrPortFrom(ipA, 1001), netip.AddrPortFrom(ipB, 1002)
	for name, foreign := range map[string][]string{
		"control character": {"CPath=/zc", "x\x00y"},
		"fails to publish":  {"CPath=/zc", "x=y"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBench(map[netip.AddrPort]string{a: "Terrasse", bb: "Bad"}, map[string]*claim{
				"one-s": {ports: []uint16{1001, 1002}, txts: [][]string{foreign, txt}},
			})
			b.step(t, a, bb) // the fake refuses to publish any other TXT
		})
	}
}

func TestSharedNamesAreForgotten(t *testing.T) {
	t.Parallel()
	a, bb := netip.AddrPortFrom(ipA, 1001), netip.AddrPortFrom(ipB, 1002)
	b := newBench(map[netip.AddrPort]string{a: "Terrasse", bb: "Bad"}, oneS(1001, 1002))
	for i := range 50 {
		b.claims[fmt.Sprint("foreign", i)] = &claim{ports: []uint16{1, 2}}
	}
	b.step(t, a, bb)
	b.claims = nil
	for range 50 {
		b.step(t, a, bb) // silent in mDNS, still serving
	}
	if len(b.shared) != 0 {
		t.Errorf("%d names are remembered, want none", len(b.shared))
	}
	b.services = nil // now switched off
	b.step(t, a, bb)
	b.step(t)
	b.services = map[netip.AddrPort]string{a: "Terrasse", bb: "Bad"}
	b.claims = oneS(1001, 1002)
	b.step(t, a, bb)
}

// srv is an SRV record of an instance.
func srv(name string, port uint16) record {
	return record{labels: append([]string{name}, service...), typ: typeSRV, port: port}
}

func TestCollectKeepsABoundedNumber(t *testing.T) {
	t.Parallel()
	claims := map[string]*claim{}
	for p := range 100 { // packets
		recs := make([]record, 0, 300)
		for i := range 100 {
			recs = append(recs, srv(fmt.Sprintf("n%d-%d", p, i), 1), srv("one-s", uint16(100*p+i)), //nolint:gosec // small
				record{labels: append([]string{"one-s"}, service...), typ: typeTXT, txt: []string{fmt.Sprint(p, i)}})
		}
		collect(claims, recs)
	}
	most := 0
	for _, c := range claims {
		most = max(most, len(c.ports), len(c.txts))
	}
	if len(claims) > 256 || most > 64 {
		t.Errorf("%d names, up to %d ports or TXT records; want at most 256 and 64", len(claims), most)
	}
}

// One crowded packet must not displace what the speakers sent.
func TestCollectKeepsSpeakersNextToACrowdedPacket(t *testing.T) {
	t.Parallel()
	recs, err := parseResponse(packet(120))
	if err != nil {
		t.Fatal(err)
	}
	crowded := make([]record, 0, 1000)
	for i := range 500 {
		crowded = append(crowded, srv(fmt.Sprint("n", i), 1), srv("one-s", uint16(1+i))) //nolint:gosec // small
	}
	for _, packets := range [][][]record{{crowded, recs}, {recs, crowded}} {
		claims := map[string]*claim{}
		names := 0
		for _, p := range packets {
			names += len(collect(claims, p))
		}
		if c := claims["one-s"]; c == nil || !slices.Contains(c.ports, 57358) || len(c.txts) != 1 {
			t.Errorf("the speaker's record is gone: %+v", c)
		}
		if names > 100 {
			t.Errorf("%d names to query, want at most 100", names)
		}
	}
}

func TestQueriesPerRoundAreBounded(t *testing.T) {
	t.Parallel()
	asked := map[string]bool{}
	n := len(unasked(asked, []string{"one-s", "one-s"}))
	for i := range 1000 {
		n += len(unasked(asked, []string{"one-s", fmt.Sprint(i)}))
	}
	if n != maxQueries {
		t.Errorf("%d queries, want %d", n, maxQueries)
	}
}

func TestUnreachableSpeakerIsAskedOnce(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		err  error
		want int // probes for 5 ports, 6 paths and 2 speakers
	}{
		{"refused", &net.OpError{Op: "dial", Err: errors.New("refused")}, 10},
		{"timeout", context.DeadlineExceeded, 2},
		{"other path", errors.New("HTTP 404"), 60},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			b := newBench(nil, crowd(5, 5))
			n := 0
			b.info = func(context.Context, netip.AddrPort, string) (string, error) { n++; return "", c.err }
			b.step(t)
			if n != c.want {
				t.Errorf("%d probes, want %d", n, c.want)
			}
		})
	}
}

func TestSharedNamesAreQueriedFirst(t *testing.T) {
	t.Parallel()
	b := newBench(nil, oneS(1001, 1002))
	var known []string
	b.browse = func(_ context.Context, names []string) (map[string]*claim, error) {
		known = names
		return b.claims, nil
	}
	b.step(t)
	b.step(t)
	if !slices.Equal(known, []string{"one-s"}) {
		t.Errorf("queried first: %q, want one-s", known)
	}
	for i := range 1000 {
		b.shared[fmt.Sprint(i)] = 0
	}
	b.step(t)
	if len(known) == 0 || len(known) >= maxQueries {
		t.Errorf("%d names are queried first, want some of %d queries left for new names", len(known), maxQueries)
	}
}
