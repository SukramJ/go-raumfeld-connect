// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/SukramJ/go-raumfeld-connect/internal/host"
	"github.com/SukramJ/go-raumfeld-connect/internal/upnp"
	"github.com/SukramJ/go-raumfeld-connect/internal/zone"
)

// keeper remembers what rooms had before their takeover until they have it
// back: in a file each, so that a process that ended hard does not lose it,
// and in late for the rooms that did not answer when they were to get it.
// Those are tried again until they answer or the next session inherits it.
//
// A nil *keeper remembers nothing.
type keeper struct {
	log    *slog.Logger
	o      playOptions
	owners *zoneOwners
	dir    string // "" = no files
	ctx    context.Context
	wg     sync.WaitGroup

	mu   sync.Mutex
	late map[string]*saved  // by saved.key
	back map[string]standby // by stateKey: put back lately
}

// standby is the power state a room was put back to. The speaker needs about
// ten seconds to show it (measured 2026-10-15 for automatic standby); a
// takeover before that would read the room as awake, and leave it so.
type standby struct {
	power string
	at    time.Time
}

const standbyShown = 15 * time.Second

// restored notes that the room was put back to s.
func (k *keeper) restored(roomUDN string, s *saved) {
	if k == nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.back[stateKey(roomUDN)] = standby{s.power, time.Now()}
}

// power returns the power state a room is in or on its way to; read is what
// it shows.
func (k *keeper) power(roomUDN, read string) string {
	if k == nil {
		return read
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if b, ok := k.back[stateKey(roomUDN)]; ok && b.power != "" && time.Since(b.at) < standbyShown {
		return b.power
	}
	return read
}

const (
	maxPutBackPause = time.Minute
	// maxPutBackTries bounds the tries with a room that answers but refuses a
	// step: every try stops the room and sets its volume.
	maxPutBackTries = 5
	maxStateFile    = 1 << 20
)

// newKeeper returns a keeper that works until ctx ends. It starts to put
// back the rooms an earlier process left files for in dir.
func newKeeper(ctx context.Context, log *slog.Logger, o playOptions, owners *zoneOwners, dir string) *keeper {
	k := &keeper{log: log, o: o, owners: owners, dir: dir, ctx: ctx, late: map[string]*saved{}, back: map[string]standby{}}
	if dir == "" {
		return k
	}
	files, err := filepath.Glob(filepath.Join(dir, "room-*.json"))
	if err != nil {
		log.Warn("play.state_file", slog.String("err", err.Error()))
	}
	for _, file := range files {
		s, err := readSaved(file)
		if err != nil {
			log.Warn("play.state_file", slog.String("err", err.Error()))
			_ = os.Remove(file)
			continue
		}
		s.key = strings.TrimSuffix(filepath.Base(file), ".json")
		log.Info("play.left_over", slog.String("room", s.room))
		k.retry(s, 0) //nolint:contextcheck // k.ctx is ctx
	}
	return k
}

// record is the file form of saved.
type record struct {
	Room     string   `json:"room"`
	URI      string   `json:"uri"`
	MetaData string   `json:"metadata"`
	Volume   int      `json:"volume"`
	Power    string   `json:"power"`
	Formed   bool     `json:"formed"`
	Woken    bool     `json:"woken"`
	Own      []string `json:"own"`
	Former   bool     `json:"former"`
}

func readSaved(file string) (*saved, error) {
	f, err := os.Open(file) //nolint:gosec // a file of the service's state directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxStateFile))
	if err != nil {
		return nil, err
	}
	var r record
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if r.Room == "" {
		return nil, fmt.Errorf("%s: no room", file)
	}
	return &saved{
		media:  upnp.MediaInfo{CurrentURI: r.URI, CurrentURIMetaData: r.MetaData},
		volume: r.Volume, power: r.Power, room: r.Room, formed: r.Formed, woken: r.Woken, own: r.Own, former: r.Former,
	}, nil
}

// keep writes down what t's room had before. Without a file the session
// goes on: only a hard end of the process then loses the state.
func (k *keeper) keep(t *target, s *saved) {
	s.room, s.formed, s.woken = t.zone.Room.Name, t.formed != nil, t.woken
	key := stateKey(t.zone.Room.UDN)
	if k == nil || k.dir == "" {
		s.key = key
		return
	}
	if s.key != key {
		k.forget(s) // handed over from another room of the zone
		s.key = key
	}
	if err := k.write(s); err != nil {
		k.log.Warn("play.state_file", slog.String("err", err.Error()))
	}
}

// stateKey names a room's file. The UDN comes from the network.
func stateKey(udn string) string {
	return "room-" + strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, udn[:min(len(udn), 100)])
}

// write replaces the file as a whole. CreateTemp makes it 0600: a source's
// address can tell more than others should read.
func (k *keeper) write(s *saved) (err error) {
	b, err := json.Marshal(record{
		Room: s.room, URI: s.media.CurrentURI, MetaData: s.media.CurrentURIMetaData,
		Volume: s.volume, Power: s.power, Formed: s.formed, Woken: s.woken, Own: s.own, Former: s.former,
	})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(k.dir, "new-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	_, err = tmp.Write(b)
	if err := errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(k.dir, s.key+".json"))
}

// forget drops what was kept: the room has it back, or somebody chose
// another source for it.
func (k *keeper) forget(s *saved) {
	if k == nil || k.dir == "" || s.key == "" {
		return
	}
	if err := os.Remove(filepath.Join(k.dir, s.key+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		k.log.Warn("play.state_file", slog.String("err", err.Error()))
	}
}

// later tries again to put back a room that did not answer.
func (k *keeper) later(s *saved) {
	if k == nil {
		return
	}
	if k.dir != "" {
		// Part of it may be done, which a next process must know.
		if err := k.write(s); err != nil {
			k.log.Warn("play.state_file", slog.String("err", err.Error()))
		}
	}
	k.retry(s, k.o.retryPause())
}

// retry tries to put back s until nothing is left to do. s belongs to who
// took it out of late; the others must not read it.
func (k *keeper) retry(s *saved, pause time.Duration) {
	key, room := s.key, s.room
	k.add(key, s)
	k.wg.Go(func() {
		var last string
		for rest(k.ctx, pause) {
			err := k.putBack(key, room, s)
			if err == nil {
				return
			}
			if msg := err.Error(); msg != last && k.ctx.Err() == nil {
				last = msg
				k.log.Warn("play.not_restored", slog.String("room", room), slog.String("err", msg))
			}
			pause = min(max(2*pause, k.o.retryPause()), maxPutBackPause)
		}
	})
}

func (k *keeper) add(key string, s *saved) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.late[key] = s
}

func (k *keeper) isLate(key string, s *saved) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.late[key] == s
}

// take takes s out of late, unless a session has inherited it.
func (k *keeper) take(key string, s *saved) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.late[key] != s {
		return false
	}
	delete(k.late, key)
	return true
}

// wait waits for the tries to end; they do with the keeper's ctx.
func (k *keeper) wait() { k.wg.Wait() }

var errInUse = errors.New("another receiver plays in the zone")

// putBack tries once. It returns nil when there is nothing left to do.
func (k *keeper) putBack(key, room string, s *saved) error {
	if !k.isLate(key, s) {
		return nil
	}
	ctx, cancel := context.WithTimeout(k.ctx, k.o.restoreTimeout())
	defer cancel()
	o := k.o
	o.room, o.formZone = room, false
	t, err := resolve(ctx, k.log, o)
	var nz *zone.NoZoneError
	if errors.As(err, &nz) {
		// It has no zone renderer to put anything back through.
		if k.take(key, s) {
			k.forget(s)
		}
		return nil
	}
	if err != nil {
		return err
	}
	id := "restore " + key
	if !k.owners.acquireIdle(t.zone.UDN, id) {
		return errInUse
	}
	defer k.owners.release(t.zone.UDN, id)
	if !k.take(key, s) {
		return nil
	}
	t.woken = s.woken
	if s.formed {
		t.formed = &host.Room{Name: room, UDN: t.zone.Room.UDN}
	}
	if err := t.restore(ctx, k.log, s); err != nil {
		if s.tries < maxPutBackTries {
			k.add(key, s)
			return err
		}
		k.log.Error("play.given_up", slog.String("room", room), slog.String("err", err.Error()))
	}
	k.restored(t.zone.Room.UDN, s)
	k.forget(s)
	return nil
}

// inherit returns what the room had before an earlier session, if it has
// not got it back yet, and leaves the room to the caller, who holds its
// zone. uri is what the zone plays: a zone can also carry the address of a
// session in another of its rooms.
func (k *keeper) inherit(roomUDN, uri string) *saved {
	if k == nil {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	s := k.late[stateKey(roomUDN)]
	for _, l := range k.late {
		if s == nil && uri != "" && l.owns(uri) {
			s = l
		}
	}
	if s != nil {
		delete(k.late, s.key)
	}
	return s
}
