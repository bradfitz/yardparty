// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package spicedesk

import (
	"github.com/bradfitz/yardparty/rdp"
)

// Cursor channel messages.
const (
	msgCursorInit     = 101
	msgCursorReset    = 102
	msgCursorSet      = 103
	msgCursorMove     = 104
	msgCursorHide     = 105
	msgCursorInvalOne = 107
	msgCursorInvalAll = 108

	cursorFlagNone      = 1
	cursorFlagCacheMe   = 2
	cursorFlagFromCache = 4

	cursorAlpha = 0
	cursorMono  = 1
)

func (s *session) handleCursor(typ uint16, body []byte) error {
	r := &rd{b: body}
	switch typ {
	case msgCursorInit, msgCursorSet:
		x, y := int(int16(r.u16())), int(int16(r.u16()))
		if typ == msgCursorInit {
			r.u16() // trail length
			r.u16() // trail frequency
		}
		visible := r.u8() != 0
		shape, none := s.parseCursor(r)
		s.mu.Lock()
		s.pointer.X, s.pointer.Y = x, y
		s.pointer.Visible = visible && !none
		if shape != nil {
			s.pointer.Shape = shape
		}
		s.mu.Unlock()
	case msgCursorMove:
		x, y := int(int16(r.u16())), int(int16(r.u16()))
		s.mu.Lock()
		s.pointer.X, s.pointer.Y = x, y
		s.mu.Unlock()
	case msgCursorHide:
		s.mu.Lock()
		s.pointer.Visible = false
		s.mu.Unlock()
	case msgCursorInvalOne:
		id := r.u64()
		s.mu.Lock()
		delete(s.cursors, id)
		s.mu.Unlock()
	case msgCursorInvalAll, msgCursorReset:
		s.mu.Lock()
		clear(s.cursors)
		s.mu.Unlock()
	}
	return nil
}

// parseCursor decodes a SpiceCursor. It returns nil if the shape is
// unchanged or unsupported, and none if there is no cursor.
func (s *session) parseCursor(r *rd) (shape *rdp.PointerShape, none bool) {
	flags := r.u16()
	if flags&cursorFlagNone != 0 {
		return nil, true
	}
	unique := r.u64()
	typ := r.u8()
	w, h := int(r.u16()), int(r.u16())
	hx, hy := int(r.u16()), int(r.u16())
	if r.err {
		return nil, false
	}
	if flags&cursorFlagFromCache != 0 {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cursors[unique], false
	}
	data := r.b[r.off:]
	ps := &rdp.PointerShape{ID: unique, Width: w, Height: h, HotX: hx, HotY: hy}
	switch typ {
	case cursorAlpha: // premultiplied? SPICE sends ARGB32, straight alpha
		if len(data) < w*h*4 {
			return nil, false
		}
		ps.BGRA = append([]byte(nil), data[:w*h*4]...)
	case cursorMono: // AND mask then XOR mask, 1 bpp, rows padded to bytes
		stride := (w + 7) / 8
		if len(data) < 2*stride*h {
			return nil, false
		}
		ps.And = make([]byte, w*h)
		ps.Xor = make([]byte, w*h)
		for y := range h {
			for x := range w {
				bit := byte(0x80 >> (x % 8))
				if data[y*stride+x/8]&bit != 0 {
					ps.And[y*w+x] = 1
				}
				if data[(h+y)*stride+x/8]&bit != 0 {
					ps.Xor[y*w+x] = 1
				}
			}
		}
	default:
		return nil, false
	}
	if flags&cursorFlagCacheMe != 0 {
		s.mu.Lock()
		s.cursors[unique] = ps
		s.mu.Unlock()
	}
	return ps, false
}
