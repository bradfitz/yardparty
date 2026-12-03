// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

// Package rdp implements a minimal RDP server suitable for sharing (shadowing)
// an existing desktop with remote clients such as mstsc.exe, FreeRDP and
// Microsoft's "Windows App".
//
// The implementation follows [MS-RDPBCGR]. It supports Enhanced RDP Security
// (TLS) only. Standard RDP Security (RC4) is not implemented.
package rdp

import (
	"encoding/binary"
	"errors"
	"unicode/utf16"
)

var errShort = errors.New("rdp: short buffer")

// reader is a bounds-checked little-endian reader over a byte slice.
// Reads past the end set err and return zero values, so callers can check
// err once after a sequence of reads.
type reader struct {
	b   []byte
	err error
}

func (r *reader) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || n > len(r.b) {
		r.err = errShort
		r.b = nil
		return nil
	}
	v := r.b[:n:n]
	r.b = r.b[n:]
	return v
}

func (r *reader) u8() uint8 {
	b := r.take(1)
	if b == nil {
		return 0
	}
	return b[0]
}

func (r *reader) u16() uint16 {
	b := r.take(2)
	if b == nil {
		return 0
	}
	return binary.LittleEndian.Uint16(b)
}

func (r *reader) u16be() uint16 {
	b := r.take(2)
	if b == nil {
		return 0
	}
	return binary.BigEndian.Uint16(b)
}

func (r *reader) u32() uint32 {
	b := r.take(4)
	if b == nil {
		return 0
	}
	return binary.LittleEndian.Uint32(b)
}

func (r *reader) skip(n int) { r.take(n) }

func (r *reader) len() int { return len(r.b) }

// writer is an append-only little-endian byte builder.
type writer struct {
	b []byte
}

func (w *writer) u8(v uint8)     { w.b = append(w.b, v) }
func (w *writer) u16(v uint16)   { w.b = binary.LittleEndian.AppendUint16(w.b, v) }
func (w *writer) u16be(v uint16) { w.b = binary.BigEndian.AppendUint16(w.b, v) }
func (w *writer) u32(v uint32)   { w.b = binary.LittleEndian.AppendUint32(w.b, v) }
func (w *writer) bytes(v []byte) { w.b = append(w.b, v...) }
func (w *writer) zeros(n int)    { w.b = append(w.b, make([]byte, n)...) }
func (w *writer) len() int       { return len(w.b) }
func (w *writer) putU16(off int, v uint16) {
	binary.LittleEndian.PutUint16(w.b[off:], v)
}

// utf16String decodes a little-endian UTF-16 byte slice, stopping at the
// first NUL.
func utf16String(b []byte) string {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		c := binary.LittleEndian.Uint16(b[i:])
		if c == 0 {
			break
		}
		u = append(u, c)
	}
	return string(utf16.Decode(u))
}
