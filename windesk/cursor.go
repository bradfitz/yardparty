// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package windesk

import (
	"unsafe"

	"github.com/bradfitz/yardparty/rdp"
)

var (
	procGetDIBits = gdi32.NewProc("GetDIBits")
	procGetObject = gdi32.NewProc("GetObjectW")
)

type bitmapT struct {
	Type       int32
	Width      int32
	Height     int32
	WidthBytes int32
	Planes     uint16
	BitsPixel  uint16
	Bits       uintptr
}

// Pointer implements rdp.PointerSource.
func (d *Desktop) Pointer() (st rdp.PointerState, err error) {
	d.t.do(func() { st, err = d.pointer() })
	return st, err
}

func (d *Desktop) pointer() (rdp.PointerState, error) {
	ci := cursorInfo{Size: uint32(unsafe.Sizeof(cursorInfo{}))}
	if r, _, err := procGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci))); r == 0 {
		return rdp.PointerState{}, err
	}
	const cursorShowing = 1
	st := rdp.PointerState{
		Visible: ci.Flags&cursorShowing != 0 && ci.Cursor != 0,
		X:       int(ci.Pos.X),
		Y:       int(ci.Pos.Y),
	}
	if !st.Visible {
		return st, nil
	}
	if ci.Cursor != d.lastCursor || d.lastShape == nil {
		d.lastCursor = ci.Cursor
		d.lastShape = d.readCursor(ci.Cursor)
	}
	st.Shape = d.lastShape
	return st, nil
}

// bitmapBits reads hbm as a top-down DIB with the given bit depth (1 or
// 32) and returns its pixel rows and row stride.
func (d *Desktop) bitmapBits(hbm uintptr, bpp int) (bits []byte, w, h, stride int, ok bool) {
	var bm bitmapT
	if r, _, _ := procGetObject.Call(hbm, unsafe.Sizeof(bm), uintptr(unsafe.Pointer(&bm))); r == 0 {
		return nil, 0, 0, 0, false
	}
	w, h = int(bm.Width), int(bm.Height)
	if w <= 0 || h <= 0 || w > 512 || h > 1024 {
		return nil, 0, 0, 0, false
	}
	stride = ((w*bpp + 31) / 32) * 4
	bits = make([]byte, stride*h)
	var bi struct {
		hdr    bitmapInfoHeader
		colors [2]uint32
	}
	bi.hdr = bitmapInfoHeader{
		Size:     uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		Width:    int32(w),
		Height:   -int32(h),
		Planes:   1,
		BitCount: uint16(bpp),
	}
	const dibRGBColors = 0
	r, _, _ := procGetDIBits.Call(d.screen, hbm, 0, uintptr(h), uintptr(unsafe.Pointer(&bits[0])), uintptr(unsafe.Pointer(&bi)), dibRGBColors)
	if int(r) != h {
		return nil, 0, 0, 0, false
	}
	return bits, w, h, stride, true
}

// readCursor converts a cursor handle into an rdp.PointerShape. It
// returns nil (meaning the default arrow) if the cursor can't be read.
func (d *Desktop) readCursor(hc uintptr) *rdp.PointerShape {
	var ii iconInfo
	if r, _, _ := procGetIconInfo.Call(hc, uintptr(unsafe.Pointer(&ii))); r == 0 {
		return nil
	}
	defer func() {
		if ii.Mask != 0 {
			procDeleteObject.Call(ii.Mask)
		}
		if ii.Color != 0 {
			procDeleteObject.Call(ii.Color)
		}
	}()
	if ii.Mask == 0 {
		return nil
	}
	mask, mw, mh, mstride, ok := d.bitmapBits(ii.Mask, 1)
	if !ok {
		return nil
	}
	bit := func(x, y int) byte {
		return (mask[y*mstride+x/8] >> (7 - x%8)) & 1
	}
	s := &rdp.PointerShape{
		ID:   uint64(hc),
		HotX: int(ii.XHotspot),
		HotY: int(ii.YHotspot),
	}

	if ii.Color == 0 {
		// Monochrome cursor: the mask is double height, AND above XOR.
		w, h := mw, mh/2
		s.Width, s.Height = w, h
		s.And = make([]byte, w*h)
		s.Xor = make([]byte, w*h)
		for y := range h {
			for x := range w {
				s.And[y*w+x] = bit(x, y)
				s.Xor[y*w+x] = bit(x, y+h)
			}
		}
		return s
	}

	color, w, h, cstride, ok := d.bitmapBits(ii.Color, 32)
	if !ok || mw != w || mh < h {
		return nil
	}
	s.Width, s.Height = w, h
	s.BGRA = make([]byte, w*h*4)
	s.And = make([]byte, w*h)
	hasAlpha := false
	for y := range h {
		copy(s.BGRA[y*w*4:(y+1)*w*4], color[y*cstride:y*cstride+w*4])
	}
	for i := 3; i < len(s.BGRA); i += 4 {
		if s.BGRA[i] != 0 {
			hasAlpha = true
			break
		}
	}
	for y := range h {
		for x := range w {
			s.And[y*w+x] = bit(x, y)
		}
	}
	if !hasAlpha {
		// Old-style color cursor with AND/XOR semantics, which may
		// invert the screen (like the I-beam).
		s.NoAlpha = true
		return s
	}
	for p := range s.And {
		px := s.BGRA[p*4 : p*4+4]
		if px[3] != 0 && px[3] != 0xFF {
			// Cursor alpha is premultiplied; RDP wants straight alpha.
			for c := range 3 {
				px[c] = byte(min(255, int(px[c])*255/int(px[3])))
			}
		}
		// With an alpha channel, transparency comes from alpha.
		s.And[p] = 0
		if px[3] == 0 {
			s.And[p] = 1
		}
	}
	return s
}
