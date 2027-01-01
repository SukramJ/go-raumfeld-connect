// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/SukramJ/go-raumfeld-connect/internal/stream"
)

const (
	// restartPause is the time before the first restart of a receiver; it
	// doubles with every further one, up to maxRestartPause, and starts
	// over once a receiver has run for longer than that.
	restartPause    = time.Second
	maxRestartPause = 5 * time.Minute
	// stopGrace is how long the end of a receiver may come before the
	// request to stop: a supervisor or a terminal signals the receivers'
	// processes and this one together.
	stopGrace = 200 * time.Millisecond
)

// supervised is one room's receiver, started again when its process ends
// while others still run.
type supervised struct {
	log    *slog.Logger
	kind   string
	room   string
	start  func(context.Context) (receiver, error)
	follow func(context.Context, receiver) error // returns when the receiver has ended
	up     *atomic.Int32                         // receivers running, all rooms

	stream atomic.Pointer[stream.Handler] // of the current process
}

// instance is a started receiver with the ctx everything around it uses.
type instance struct {
	receiver

	ctx    context.Context
	cancel context.CancelFunc
}

func (s *supervised) launch(ctx context.Context) (*instance, error) {
	ctx, cancel := context.WithCancel(ctx)
	rcv, err := s.start(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	if old := s.stream.Swap(stream.NewHandler(rcv.source, s.log)); old != nil {
		old.End()
	}
	return &instance{receiver: rcv, ctx: ctx, cancel: cancel}, nil
}

func (s *supervised) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := s.stream.Load()
	if h == nil { // not started yet
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	h.ServeHTTP(w, r)
}

// rest waits for d and reports whether ctx still runs.
func rest(ctx context.Context, d time.Duration) bool { return sleep(ctx, d) == nil }

// run follows inst and its successors until ctx ends. A first launch that
// failed with err, and so has no inst, counts as a receiver that ended. It gives up with an
// error when no receiver is left running: the process then ends, and its
// own supervisor starts everything anew.
func (s *supervised) run(ctx context.Context, inst *instance, err error) error {
	pause := restartPause
	for {
		started := time.Now()
		if inst != nil {
			err = s.follow(inst.ctx, inst.receiver) //nolint:contextcheck // launch derived it from ctx
			inst.cancel()
		}
		if ctx.Err() != nil {
			// The stop is wanted, however the process took it: the signal
			// may also have reached it before this process.
			if err != nil {
				s.log.Info(s.kind+".stopped", slog.String("err", err.Error()))
			}
			return nil
		}
		left := s.up.Add(-1)
		if !rest(ctx, stopGrace) {
			return nil
		}
		s.log.Error(s.kind+".ended", slog.Any("err", err))
		if left == 0 {
			return fmt.Errorf("%s receiver of room %q was the last one running: %w", s.kind, s.room, err)
		}
		if time.Since(started) > maxRestartPause {
			pause = restartPause
		}
		for {
			s.log.Info(s.kind+".restart", slog.Duration("in", pause))
			if !rest(ctx, pause) {
				return nil
			}
			pause = min(2*pause, maxRestartPause)
			if inst, err = s.launch(ctx); err == nil {
				s.up.Add(1)
				break
			}
			s.log.Error(s.kind+".start", slog.String("err", err.Error()))
		}
	}
}
