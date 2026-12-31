// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package stream

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// rushed is a Source without pacing: it fills a connection at once. It
// notes when two readers use it at the same time.
type rushed struct {
	reads   atomic.Int64
	readers atomic.Int32
	shared  atomic.Bool
}

func (s *rushed) Format() Format { return CD }

func (s *rushed) Read(p []byte) (int, error) {
	if s.readers.Add(1) > 1 {
		s.shared.Store(true)
	}
	defer s.readers.Add(-1)
	s.reads.Add(1)
	return len(p), nil
}

// request sends a request on a connection of its own.
func request(t *testing.T, addr, method string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	send(t, conn, method)
	return conn
}

func send(t *testing.T, conn net.Conn, method string) {
	t.Helper()
	if _, err := io.WriteString(conn, method+" /zone.wav HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
}

func TestHandlerTakeoverFromClientThatDoesNotRead(t *testing.T) {
	t.Parallel()
	src := &rushed{}
	srv := httptest.NewServer(NewHandler(src, slog.New(slog.DiscardHandler)))
	// The client connections are closed first (LIFO), so Close cannot hang.
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().String()

	request(t, addr, http.MethodGet)
	// The source stands still once the connection is full.
	deadline := time.Now().Add(20 * time.Second)
	for last := int64(-1); ; {
		time.Sleep(300 * time.Millisecond)
		n := src.reads.Load()
		if n > 0 && n == last {
			break
		}
		if last = n; time.Now().After(deadline) {
			t.Fatal("the connection never filled up")
		}
	}

	second := request(t, addr, http.MethodGet)
	_ = second.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(second), nil) //nolint:bodyclose // Close would read the endless stream; the connection is closed instead
	if err != nil {
		t.Fatalf("no answer for the next client: %v", err)
	}
	h := make([]byte, 44)
	if _, err := io.ReadFull(resp.Body, h); err != nil || !bytes.Equal(h, wavHeader(CD)) {
		t.Fatalf("header = % x, %v", h, err)
	}
	if src.shared.Load() {
		t.Error("two clients read the source at the same time")
	}
}

// A client that reads gets a complete response when the next one takes
// over, and can go on using its connection.
func TestHandlerTakeoverEndsReadingClientCleanly(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(NewHandler(NewTone(440, 0.1, 0), slog.New(slog.DiscardHandler)))
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().String()

	first := request(t, addr, http.MethodGet)
	br := bufio.NewReader(first)
	resp, err := http.ReadResponse(br, nil) //nolint:bodyclose // Close would read the endless stream; the connection is closed instead
	if err != nil {
		t.Fatal(err)
	}
	second := request(t, addr, http.MethodGet)
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("the first stream was cut: %v", err)
	}
	_ = second.Close()
	time.Sleep(time.Second)

	send(t, first, http.MethodGet)
	_ = first.SetReadDeadline(time.Now().Add(5 * time.Second))
	if resp, err = http.ReadResponse(br, nil); err != nil { //nolint:bodyclose // Close would read the endless stream; the connection is closed instead
		t.Fatalf("second request on the connection: %v", err)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 3*tenth)); err != nil {
		t.Fatalf("second stream on the connection: %v", err)
	}
}

// stuckWriter blocks in Write until released and knows no deadline.
type stuckWriter struct {
	http.ResponseWriter
	writing, release chan struct{}
}

func (w *stuckWriter) Write(p []byte) (int, error) {
	select {
	case w.writing <- struct{}{}:
	default:
	}
	<-w.release
	return len(p), nil
}

func TestHandlerWaitingRequestEndsWithItsClient(t *testing.T) {
	t.Parallel()
	src := &rushed{}
	h := NewHandler(src, slog.New(slog.DiscardHandler))
	get := func(ctx context.Context, w http.ResponseWriter) <-chan struct{} {
		done := make(chan struct{})
		r := httptest.NewRequest(http.MethodGet, "/zone.wav", strings.NewReader("")).WithContext(ctx)
		go func() { defer close(done); h.ServeHTTP(w, r) }()
		return done
	}
	stuck := &stuckWriter{ResponseWriter: httptest.NewRecorder(), writing: make(chan struct{}, 1), release: make(chan struct{})}
	first := get(t.Context(), stuck)
	<-stuck.writing

	ctx, cancel := context.WithCancel(t.Context())
	waiting := get(ctx, httptest.NewRecorder())
	time.Sleep(50 * time.Millisecond)
	cancel()
	ended := true
	select {
	case <-waiting:
	case <-time.After(2 * time.Second):
		ended = false
		t.Error("the request outlived its client")
	}
	if ended && src.reads.Load() != 0 {
		t.Error("the source was read while the first client still held it")
	}
	close(stuck.release)
	<-first
	<-waiting
}

// The deadline of a lost stream does not reach later requests of any kind
// on the same connection.
func TestConnectionServesOtherRequestsAfterTakeover(t *testing.T) {
	t.Parallel()
	for _, method := range []string{http.MethodHead, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(NewHandler(NewTone(440, 0.1, 0), slog.New(slog.DiscardHandler)))
			t.Cleanup(srv.Close)
			first := request(t, srv.Listener.Addr().String(), http.MethodGet)
			br := bufio.NewReader(first)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatal(err)
			}
			request(t, srv.Listener.Addr().String(), http.MethodGet)
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			time.Sleep(time.Second)

			send(t, first, method)
			_ = first.SetReadDeadline(time.Now().Add(5 * time.Second))
			resp, err = http.ReadResponse(br, &http.Request{Method: method})
			if err != nil {
				t.Fatalf("%s on the connection: %v", method, err)
			}
			_ = resp.Body.Close()
		})
	}
}
