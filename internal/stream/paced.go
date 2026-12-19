// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package stream

import (
	"io"
	"time"
)

// Paced reads from a producer no faster than playback pace. Some producers
// decode as fast as they are read: librespot's pipe backend, read without
// pacing, wrote 6153 s of audio (28 tracks ended) in 75 s (measured
// 2026-12-19), while a
// reader paced at 176400 B/s kept its position in real time. A Live in
// front of such a producer would read ahead and drop the surplus, so the
// producer is wrapped in Paced first.
type Paced struct {
	r     io.Reader
	bps   float64
	chunk int

	start time.Time
	read  int64 // bytes read since start
}

// NewPaced reads r at the data rate of f, in reads of at most 100 ms.
func NewPaced(r io.Reader, f Format) *Paced {
	frame := f.frameSize()
	return &Paced{r: r, bps: float64(f.BytesPerSecond()), chunk: max(frame, f.BytesPerSecond()/10/frame*frame)}
}

// pacedLag is how far reading may fall behind the clock — the producer
// paused or stalled — before the clock restarts; catching up instead would
// let the producer run ahead of real time again.
const pacedLag = 200 * time.Millisecond

// Read waits until the bytes read so far are due, then reads at most one
// chunk.
func (p *Paced) Read(b []byte) (int, error) {
	now := time.Now()
	if p.start.IsZero() || now.Sub(p.due()) > pacedLag {
		p.start, p.read = now, 0
	}
	if d := p.due().Sub(now); d > 0 {
		time.Sleep(d)
	}
	if len(b) > p.chunk {
		b = b[:p.chunk]
	}
	n, err := p.r.Read(b)
	p.read += int64(n)
	return n, err
}

// due is when the bytes read so far have been played.
func (p *Paced) due() time.Time {
	return p.start.Add(time.Duration(float64(p.read) / p.bps * float64(time.Second)))
}
