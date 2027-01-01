// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package main

import "sync"

// zoneOwners lets one bridge at a time play to a zone. Rooms grouped in one
// zone share its renderer, and a room can be offered over AirPlay and
// Spotify, so a second receiver of that zone must not take it over; it
// waits. Owners and waiters are therefore receivers (bridge.id), not rooms.
// When the owner's session ends while another receiver waits, the zone is
// handed over as it is, with the state saved before the first takeover,
// instead of being restored and taken over again: restore followed at once
// by a takeover left the zone TRANSITIONING (measured 2026-10-15).
type zoneOwners struct {
	mu      sync.Mutex
	owner   map[string]string          // zone UDN → receiver playing to it
	waiting map[string]map[string]bool // zone UDN → receivers waiting for it
	handed  map[string]*handoff        // zone UDN → state left by the last owner
	changed chan struct{}              // closed and replaced when a zone frees up
}

// handoff is a zone passed on without restoring it.
type handoff struct {
	t *target
	s *saved // the zone's state before the first takeover
}

func newZoneOwners() *zoneOwners {
	return &zoneOwners{
		owner:   map[string]string{},
		waiting: map[string]map[string]bool{},
		handed:  map[string]*handoff{},
		changed: make(chan struct{}),
	}
}

// acquire claims the zone for rcv. It fails with the current owner when
// another receiver holds it; otherwise it returns the state handed over by the
// previous owner, if any.
func (z *zoneOwners) acquire(zoneUDN, rcv string) (owner string, ho *handoff, ok bool) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if o, held := z.owner[zoneUDN]; held && o != rcv {
		return o, nil, false
	}
	z.owner[zoneUDN] = rcv
	delete(z.waiting[zoneUDN], rcv)
	ho = z.handed[zoneUDN]
	delete(z.handed, zoneUDN)
	return rcv, ho, true
}

// acquireIdle claims a zone that nobody plays to and nobody is about to take
// over from the last owner.
func (z *zoneOwners) acquireIdle(zoneUDN, id string) bool {
	z.mu.Lock()
	defer z.mu.Unlock()
	if _, held := z.owner[zoneUDN]; held || z.handed[zoneUDN] != nil {
		return false
	}
	z.owner[zoneUDN] = id
	return true
}

// wait records that rcv waits for the zone.
func (z *zoneOwners) wait(zoneUDN, rcv string) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.waiting[zoneUDN] == nil {
		z.waiting[zoneUDN] = map[string]bool{}
	}
	z.waiting[zoneUDN][rcv] = true
}

// handOff passes rcv's zone to a waiting receiver and reports whether it did;
// if nobody waits, rcv keeps the zone and must restore and release it.
func (z *zoneOwners) handOff(zoneUDN, rcv string, ho *handoff) bool {
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.owner[zoneUDN] != rcv || len(z.waiting[zoneUDN]) == 0 {
		return false
	}
	delete(z.owner, zoneUDN)
	z.handed[zoneUDN] = ho
	z.wake()
	return true
}

// release gives the zone up if rcv holds it.
func (z *zoneOwners) release(zoneUDN, rcv string) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.owner[zoneUDN] != rcv {
		return
	}
	delete(z.owner, zoneUDN)
	z.wake()
}

// unwait drops rcv from every wait list but that of the zone except. A zone handed over that now has
// neither owner nor waiter is returned: the caller must restore it.
func (z *zoneOwners) unwait(rcv, except string) []*handoff {
	z.mu.Lock()
	defer z.mu.Unlock()
	var orphans []*handoff
	for zoneUDN, waiting := range z.waiting {
		if zoneUDN == except || !waiting[rcv] {
			continue
		}
		delete(waiting, rcv)
		if _, owned := z.owner[zoneUDN]; !owned && len(waiting) == 0 && z.handed[zoneUDN] != nil {
			orphans = append(orphans, z.handed[zoneUDN])
			delete(z.handed, zoneUDN)
		}
	}
	return orphans
}

// released is closed the next time a zone frees up.
func (z *zoneOwners) released() <-chan struct{} {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.changed
}

func (z *zoneOwners) wake() {
	close(z.changed)
	z.changed = make(chan struct{})
}
