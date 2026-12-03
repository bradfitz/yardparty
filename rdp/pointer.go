// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import "encoding/binary"

// PointerShape is a mouse cursor image.
type PointerShape struct {
	// ID identifies the shape. Equal IDs must mean identical shapes; the
	// server uses it to decide when to send or reuse a cached shape.
	ID uint64

	Width, Height int
	HotX, HotY    int

	// BGRA, if non-nil, is the cursor as top-down 32-bit pixels with
	// straight (non-premultiplied) alpha, Width*Height*4 bytes.
	BGRA []byte

	// NoAlpha means BGRA's alpha bytes are meaningless and the cursor
	// uses classic AND/XOR semantics: each pixel is (screen AND mask)
	// XOR color, so AND=1 with a non-black color inverts the screen.
	// And must be set.
	NoAlpha bool

	// And is the AND (transparency) mask, one byte per pixel (0 or 1),
	// top-down. It may be nil for BGRA cursors, in which case it is
	// derived from alpha.
	And []byte

	// Xor is the XOR mask for monochrome cursors (BGRA == nil), one
	// byte per pixel (0 or 1), top-down. AND=1,XOR=1 inverts the screen.
	Xor []byte
}

// PointerState is the current cursor state of a desktop.
type PointerState struct {
	Visible bool
	X, Y    int           // cursor (hotspot) position in desktop coordinates
	Shape   *PointerShape // current shape; nil means the system default arrow
}

// PointerSource is an optional interface a Desktop may implement to report
// its cursor. If a Desktop implements it, the server sends cursor shapes
// to the client (which draws the cursor locally), so captured frames
// should not include the cursor.
type PointerSource interface {
	Pointer() (PointerState, error)
}

// maxPointerSize is the largest pointer edge length that may be sent
// without the Large Pointer capability.
const maxPointerSize = 96

// newPointerUpdate encodes a fast-path New Pointer update (TS_POINTERATTRIBUTE)
// for shape, stored in the client's cache slot cacheIndex.
func newPointerUpdate(shape *PointerShape, cacheIndex int) fastPathUpdate {
	w, h := shape.Width, shape.Height
	xorBpp := 32
	switch {
	case shape.BGRA == nil:
		xorBpp = 1
	case shape.NoAlpha:
		xorBpp = 24
	}
	xorRow := ((w*xorBpp + 15) / 16) * 2
	andRow := ((w + 15) / 16) * 2

	xorData := make([]byte, xorRow*h)
	andData := make([]byte, andRow*h)
	for i := range h {
		y := h - 1 - i // rows are stored bottom-up
		xr := xorData[i*xorRow:]
		ar := andData[i*andRow:]
		for x := range w {
			p := y*w + x
			var andBit bool
			if shape.And != nil {
				andBit = shape.And[p] != 0
			} else {
				andBit = shape.BGRA[p*4+3] == 0
			}
			if andBit {
				ar[x/8] |= 0x80 >> (x % 8)
			}
			switch {
			case xorBpp == 32:
				copy(xr[x*4:x*4+4], shape.BGRA[p*4:p*4+4])
			case xorBpp == 24:
				copy(xr[x*3:x*3+3], shape.BGRA[p*4:p*4+3])
			case shape.Xor[p] != 0:
				xr[x/8] |= 0x80 >> (x % 8)
			}
		}
	}

	b := make([]byte, 0, 16+len(xorData)+len(andData))
	b = binary.LittleEndian.AppendUint16(b, uint16(xorBpp))
	b = binary.LittleEndian.AppendUint16(b, uint16(cacheIndex))
	b = binary.LittleEndian.AppendUint16(b, uint16(shape.HotX))
	b = binary.LittleEndian.AppendUint16(b, uint16(shape.HotY))
	b = binary.LittleEndian.AppendUint16(b, uint16(w))
	b = binary.LittleEndian.AppendUint16(b, uint16(h))
	b = binary.LittleEndian.AppendUint16(b, uint16(len(andData)))
	b = binary.LittleEndian.AppendUint16(b, uint16(len(xorData)))
	b = append(b, xorData...)
	b = append(b, andData...)
	return fastPathUpdate{code: fpUpdatePointer, data: b}
}

func cachedPointerUpdate(cacheIndex int) fastPathUpdate {
	return fastPathUpdate{code: fpUpdateCachedPtr, data: binary.LittleEndian.AppendUint16(nil, uint16(cacheIndex))}
}

func pointerPositionUpdate(x, y int) fastPathUpdate {
	b := binary.LittleEndian.AppendUint16(nil, uint16(x))
	b = binary.LittleEndian.AppendUint16(b, uint16(y))
	return fastPathUpdate{code: fpUpdatePtrPosition, data: b}
}

// pointerCache tracks which shapes are in the client's pointer cache.
type pointerCache struct {
	size  int
	ids   []uint64 // by slot; 0 means empty
	used  []uint64 // last-use tick by slot, for LRU eviction
	clock uint64
}

// lookup returns the slot holding id and true, or the slot to (re)use
// for id and false.
func (pc *pointerCache) lookup(id uint64) (int, bool) {
	if pc.ids == nil {
		pc.ids = make([]uint64, pc.size)
		pc.used = make([]uint64, pc.size)
	}
	pc.clock++
	victim := 0
	for i, v := range pc.ids {
		if v == id {
			pc.used[i] = pc.clock
			return i, true
		}
		if pc.used[i] < pc.used[victim] {
			victim = i
		}
	}
	pc.ids[victim] = id
	pc.used[victim] = pc.clock
	return victim, false
}

// pointerTracker holds per-connection cursor state.
type pointerTracker struct {
	cache       pointerCache
	init        bool
	visible     bool
	shapeID     uint64
	x, y        int
	isDefault   bool
	lastClientX int
	lastClientY int
}

// updates returns the fast-path updates needed to bring the client's
// cursor in line with st. clientIdle reports whether the client has not
// moved the mouse recently, in which case server-side cursor movement
// (from the local user) is forwarded as a position update.
func (pt *pointerTracker) updates(st PointerState, clientIdle bool) []fastPathUpdate {
	var out []fastPathUpdate
	if !st.Visible {
		if !pt.init || pt.visible {
			out = append(out, fastPathUpdate{code: fpUpdatePtrNull})
		}
		pt.init, pt.visible = true, false
		return out
	}
	switch {
	case st.Shape == nil || st.Shape.Width > maxPointerSize || st.Shape.Height > maxPointerSize:
		if !pt.init || !pt.visible || !pt.isDefault {
			out = append(out, fastPathUpdate{code: fpUpdatePtrDefault})
		}
		pt.isDefault, pt.shapeID = true, 0
	case !pt.init || !pt.visible || pt.isDefault || st.Shape.ID != pt.shapeID:
		slot, cached := pt.cache.lookup(st.Shape.ID)
		if cached {
			out = append(out, cachedPointerUpdate(slot))
		} else {
			out = append(out, newPointerUpdate(st.Shape, slot))
		}
		pt.isDefault, pt.shapeID = false, st.Shape.ID
	}
	if pt.init && (st.X != pt.x || st.Y != pt.y) && clientIdle &&
		(st.X != pt.lastClientX || st.Y != pt.lastClientY) {
		out = append(out, pointerPositionUpdate(st.X, st.Y))
	}
	pt.x, pt.y = st.X, st.Y
	pt.init, pt.visible = true, true
	return out
}
