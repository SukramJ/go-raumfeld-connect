// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 SukramJ.

package announce

import (
	"encoding/binary"
	"errors"
	"strings"
)

// The DNS record types used here (RFC 1035, RFC 2782).
const (
	typePTR = 12
	typeTXT = 16
	typeSRV = 33
	classIN = 1
)

var errMessage = errors.New("announce: malformed DNS message")

// question is a DNS question; labels are kept apart because an instance
// name may itself contain dots.
type question struct {
	labels []string
	typ    uint16
}

// record is a resource record of one of the types above.
type record struct {
	labels []string
	typ    uint16
	port   uint16   // SRV
	target []string // PTR
	txt    []string // TXT
}

// buildQuery encodes a multicast DNS query (ID 0, no flags).
func buildQuery(qs ...question) []byte {
	b := make([]byte, 12, 128)
	binary.BigEndian.PutUint16(b[4:], uint16(len(qs))) //nolint:gosec // a handful of questions
	for _, q := range qs {
		for _, l := range q.labels {
			b = append(b, byte(len(l))) //nolint:gosec // labels come from DNS or constants, at most 63 bytes
			b = append(b, l...)
		}
		b = append(b, 0)
		b = binary.BigEndian.AppendUint16(b, q.typ)
		b = binary.BigEndian.AppendUint16(b, classIN)
	}
	return b
}

// parseResponse returns the PTR, SRV and TXT records of a response; a
// query yields none.
func parseResponse(b []byte) ([]record, error) {
	if len(b) < 12 {
		return nil, errMessage
	}
	if b[2]&0x80 == 0 {
		return nil, nil
	}
	count := func(i int) int { return int(binary.BigEndian.Uint16(b[i:])) }
	off := 12
	for range count(4) {
		_, next, err := readName(b, off)
		if err != nil {
			return nil, err
		}
		off = next + 4
	}
	var recs []record
	for range count(6) + count(8) + count(10) {
		labels, next, err := readName(b, off)
		if err != nil {
			return nil, err
		}
		if next+10 > len(b) {
			return nil, errMessage
		}
		r := record{labels: labels, typ: binary.BigEndian.Uint16(b[next:])}
		ttl := binary.BigEndian.Uint32(b[next+4:])
		start := next + 10
		off = start + int(binary.BigEndian.Uint16(b[next+8:]))
		if off > len(b) {
			return nil, errMessage
		}
		switch r.typ {
		case typeSRV:
			if off-start < 7 {
				return nil, errMessage
			}
			r.port = binary.BigEndian.Uint16(b[start+4:])
		case typePTR:
			if r.target, _, err = readName(b, start); err != nil {
				return nil, err
			}
		case typeTXT:
			if r.txt, err = readStrings(b[start:off]); err != nil {
				return nil, err
			}
		default:
			continue
		}
		if ttl == 0 { // a goodbye: the record is being withdrawn
			continue
		}
		recs = append(recs, r)
	}
	return recs, nil
}

// readName decodes the name at off, following compression pointers, and
// returns the offset behind it.
func readName(b []byte, off int) (labels []string, next int, err error) {
	next = -1
	for hops := 0; ; {
		if off >= len(b) {
			return nil, 0, errMessage
		}
		l := int(b[off])
		switch {
		case l == 0:
			if next < 0 {
				next = off + 1
			}
			return labels, next, nil
		case l&0xC0 == 0xC0:
			if off+1 >= len(b) {
				return nil, 0, errMessage
			}
			hops++
			if hops > 32 {
				return nil, 0, errMessage
			}
			if next < 0 {
				next = off + 2
			}
			off = (l&0x3F)<<8 | int(b[off+1])
		case l&0xC0 != 0 || off+1+l > len(b) || len(labels) >= 128:
			return nil, 0, errMessage
		default:
			labels = append(labels, string(b[off+1:off+1+l]))
			off += 1 + l
		}
	}
}

// readStrings splits TXT data into its non-empty strings.
func readStrings(b []byte) ([]string, error) {
	var out []string
	for len(b) > 0 {
		l := int(b[0])
		if 1+l > len(b) {
			return nil, errMessage
		}
		if l > 0 {
			out = append(out, string(b[1:1+l]))
		}
		b = b[1+l:]
	}
	return out, nil
}

// instanceOf returns the first label of <instance>.<service>.
func instanceOf(labels []string) (string, bool) {
	if len(labels) != len(service)+1 {
		return "", false
	}
	for i, l := range service {
		if !strings.EqualFold(labels[i+1], l) {
			return "", false
		}
	}
	return labels[0], true
}
