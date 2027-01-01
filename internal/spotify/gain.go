// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package spotify

import (
	"encoding/binary"
	"io"
	"math"
	"sync/atomic"
	"time"
)

// gain undoes librespot's software volume on S16 PCM. Measured 2026-12-19
// with --volume-ctrl fixed: the peak of the output was 32768·V/65535 plus
// about one LSB for five volumes V, so dividing by V/65535 restores full
// scale. The attenuated samples are already quantised: undoing a low
// volume amplifies the quantisation and dither by the same factor.
//
// Where in the stream librespot applies a new volume, relative to the hook
// call, is not measured. So that samples still at the old, louder volume
// cannot clip after a step down, a chunk is never amplified past full
// scale.
type gain struct {
	r      io.Reader
	volume atomic.Int32 // librespot's VOLUME, 0..65535
	last   atomic.Int64 // when the last non-empty read was, since epoch; 0 = never
	carry  []byte       // odd byte of a sample split across reads
}

func (g *gain) Read(p []byte) (int, error) {
	if len(p) < 2 {
		return 0, io.ErrShortBuffer
	}
	k := copy(p, g.carry)
	g.carry = g.carry[:0]
	n, err := g.r.Read(p[k:])
	if n > 0 {
		g.touch(time.Now())
	}
	n += k
	if n%2 == 1 {
		n--
		if err == nil {
			g.carry = append(g.carry, p[n])
		}
	}
	g.apply(p[:n])
	return n, err
}

// epoch is what gain.last counts from. It carries the monotonic clock: a
// change of the wall clock must not look like a silence.
var epoch = time.Now()

func (g *gain) touch(at time.Time) { g.last.Store(int64(at.Sub(epoch))) }

// lastData is when audio last arrived, the zero time if never.
func (g *gain) lastData() time.Time {
	if ns := g.last.Load(); ns != 0 {
		return epoch.Add(time.Duration(ns))
	}
	return time.Time{}
}

// apply scales p, little-endian S16, by 65535/V, at most to full scale.
// V = 0 is left as it is: nothing is left to restore, and the zone volume
// follows to 0.
func (g *gain) apply(p []byte) {
	v := g.volume.Load()
	if v <= 0 || v >= MaxVolume {
		return
	}
	f := float64(MaxVolume) / float64(v)
	var peak int
	for i := 0; i+1 < len(p); i += 2 {
		s := int(int16(binary.LittleEndian.Uint16(p[i:]))) //nolint:gosec // PCM is two's complement: reinterpreting the bits is intended
		peak = max(peak, s, -s)
	}
	if peak > 0 {
		f = min(f, math.MaxInt16/float64(peak))
	}
	for i := 0; i+1 < len(p); i += 2 {
		s := float64(int16(binary.LittleEndian.Uint16(p[i:]))) //nolint:gosec // as above
		o := int16(math.Round(min(max(s*f, math.MinInt16), math.MaxInt16)))
		binary.LittleEndian.PutUint16(p[i:], uint16(o)) //nolint:gosec // as above
	}
}
