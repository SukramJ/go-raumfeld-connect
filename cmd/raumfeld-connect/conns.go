// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"context"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"
)

const (
	// idleTimeout is how long a connection to the stream server may wait
	// for its next request. A stream in progress is not idle.
	idleTimeout = 30 * time.Second
	// maxConns is how many connections the stream server keeps. Each
	// receiver streams to one client at a time, so it is far above what
	// the zones of a household need.
	maxConns = 128
)

// connLimit bounds a server's open connections. When there are too many,
// the oldest one without a running request makes room: the newest client
// is served, and a stream in progress goes on.
type connLimit struct {
	most int

	mu   sync.Mutex
	open []net.Conn // oldest first
	busy map[net.Conn]bool
}

type connKey struct{}

// limitConns bounds srv to most connections.
func limitConns(srv *http.Server, most int) {
	l := &connLimit{most: most, busy: map[net.Conn]bool{}}
	srv.ConnState = l.state
	srv.ConnContext = func(ctx context.Context, c net.Conn) context.Context { return context.WithValue(ctx, connKey{}, c) }
	next := srv.Handler
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, ok := r.Context().Value(connKey{}).(net.Conn); ok {
			l.setBusy(c, true)
			defer l.setBusy(c, false)
		}
		next.ServeHTTP(w, r)
	})
}

func (l *connLimit) setBusy(c net.Conn, busy bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if busy {
		l.busy[c] = true
	} else {
		delete(l.busy, c)
	}
}

// state is the server's ConnState hook. The server calls it for a new
// connection before it accepts the next one.
func (l *connLimit) state(c net.Conn, s http.ConnState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch s {
	case http.StateNew:
		if len(l.open) >= l.most {
			i := slices.IndexFunc(l.open, func(o net.Conn) bool { return !l.busy[o] })
			if i < 0 {
				_ = c.Close()
				return
			}
			_ = l.open[i].Close()
			l.open = slices.Delete(l.open, i, i+1)
		}
		l.open = append(l.open, c)
	case http.StateClosed, http.StateHijacked:
		if i := slices.Index(l.open, c); i >= 0 {
			l.open = slices.Delete(l.open, i, i+1)
		}
	default:
	}
}
