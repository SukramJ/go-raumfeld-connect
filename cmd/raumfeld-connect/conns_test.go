// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"bufio"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/SukramJ/go-raumfeld-connect/internal/stream"
)

// head asks for a path on a connection of its own, which stays open.
func head(t *testing.T, addr string) (net.Conn, error) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, "HEAD / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		return nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodHead})
	if err != nil {
		return nil, err
	}
	return conn, resp.Body.Close()
}

func TestServeBoundsConnections(t *testing.T) {
	t.Parallel()
	var (
		port int
		stop func()
		err  error
	)
	for range 5 { // another test can take the port first
		port = freePort(t)
		stop, err = serve(t.Context(), slog.New(slog.DiscardHandler), port, stream.NewHandler(stream.NewTone(440, 0.1, 0), slog.New(slog.DiscardHandler)))
		if err == nil {
			break
		}
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	var resp *http.Response
	eventually(t, func() string {
		r, err := http.Get("http://" + addr + "/") //nolint:bodyclose // closed below
		if err != nil {
			return err.Error()
		}
		resp = r
		return ""
	})
	defer func() { _ = resp.Body.Close() }()

	const n = 200
	conns := make([]net.Conn, 0, n)
	for range n {
		c, err := head(t, addr) // the newest is always served
		if err != nil {
			t.Fatalf("connection %d: %v", len(conns), err)
		}
		conns = append(conns, c)
	}
	open := 0
	for _, c := range conns {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Millisecond))
		if _, err := c.Read(make([]byte, 1)); os.IsTimeout(err) {
			open++
		}
	}
	if open > 150 {
		t.Errorf("%d of %d unused connections are kept open", open, n)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 100_000)); err != nil {
		t.Errorf("the stream was cut: %v", err)
	}
}
