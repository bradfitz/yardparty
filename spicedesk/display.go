// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package spicedesk

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"log"
	"sync"

	"github.com/bradfitz/yardparty/rdp"
)

// This file implements the display channel: surfaces, the drawing
// commands a QEMU display uses (copies, fills, copy_bits), images
// (uncompressed bitmaps, JPEG, the image cache) and MJPEG video
// streams. The primary surface is drawn directly into the shared
// screen.

// Display channel messages.
const (
	msgDisplayMode             = 101
	msgDisplayMark             = 102
	msgDisplayReset            = 103
	msgDisplayCopyBits         = 104
	msgDisplayInvalList        = 105
	msgDisplayInvalAllPix      = 106
	msgDisplayInvalAllPalettes = 108
	msgDisplayStreamCreate     = 122
	msgDisplayStreamData       = 123
	msgDisplayStreamClip       = 124
	msgDisplayStreamDestroy    = 125
	msgDisplayStreamDestroyAll = 126
	msgDisplayDrawFill         = 302
	msgDisplayDrawOpaque       = 303
	msgDisplayDrawCopy         = 304
	msgDisplayDrawBlend        = 305
	msgDisplayDrawBlackness    = 306
	msgDisplayDrawWhiteness    = 307
	msgDisplayDrawInvers       = 308
	msgDisplaySurfaceCreate    = 314
	msgDisplaySurfaceDestroy   = 315
	msgDisplayStreamDataSized  = 316
	msgDisplayMonitorsConfig   = 317

	msgcDisplayInit                 = 101
	msgcDisplayPreferredCompression = 103
)

// Display channel capabilities.
const (
	capDisplaySizedStream     = 0
	capDisplayMonitorsConfig  = 1
	capDisplayPrefCompression = 6
	capDisplayMultiCodec      = 8
	capDisplayCodecMJPEG      = 9
)

// Image types.
const (
	imgBitmap            = 0
	imgFromCache         = 103
	imgSurface           = 104
	imgJPEG              = 105
	imgFromCacheLossless = 106

	imgFlagCacheMe = 1

	bmp1BitLE = 1
	bmp1BitBE = 2
	bmp4BitLE = 3
	bmp4BitBE = 4
	bmp8Bit   = 5
	bmp16Bit  = 6
	bmp24Bit  = 7
	bmp32Bit  = 8
	bmpRGBA   = 9

	bmpFlagPalFromCache = 2
	bmpFlagTopDown      = 4

	surfaceFlagPrimary = 1
	streamFlagTopDown  = 1

	ropInversSrc = 1 << 0
	ropOpPut     = 1 << 3
	ropOpXor     = 1 << 6
	ropBlackness = 1 << 7
	ropWhiteness = 1 << 8
	ropOpInvers  = 1 << 9
)

// canvas is a BGRX pixel buffer.
type canvas struct {
	w, h, stride int
	pix          []byte
}

func newCanvas(w, h int) *canvas {
	return &canvas{w: w, h: h, stride: w * 4, pix: make([]byte, w*h*4)}
}

func (c *canvas) bounds() image.Rectangle { return image.Rect(0, 0, c.w, c.h) }

type stream struct {
	surface uint32
	flags   uint8
	dest    image.Rectangle
	clip    []image.Rectangle
}

// display holds the display channel's state. Surfaces other than the
// primary one live here; the primary surface is the shared screen's
// frame, reached through the update callback.
type display struct {
	s *session

	primary  uint32 // ID of the primary surface
	surfaces map[uint32]*canvas
	cache    map[uint64]*canvas
	palettes map[uint64][]uint32
	streams  map[uint32]*stream

	warnMu sync.Mutex
	warned map[string]bool
}

func (dp *display) warnOnce(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	dp.warnMu.Lock()
	defer dp.warnMu.Unlock()
	if dp.warned[msg] {
		return
	}
	dp.warned[msg] = true
	log.Printf("spicedesk: %s", msg)
}

// rd reads little-endian fields from a message body.
type rd struct {
	b   []byte
	off int
	err bool
}

func (r *rd) need(n int) bool {
	if r.off+n > len(r.b) || r.off < 0 {
		r.err = true
		return false
	}
	return true
}
func (r *rd) u8() uint8 {
	if !r.need(1) {
		return 0
	}
	r.off++
	return r.b[r.off-1]
}
func (r *rd) u16() uint16 {
	if !r.need(2) {
		return 0
	}
	r.off += 2
	return binary.LittleEndian.Uint16(r.b[r.off-2:])
}
func (r *rd) u32() uint32 {
	if !r.need(4) {
		return 0
	}
	r.off += 4
	return binary.LittleEndian.Uint32(r.b[r.off-4:])
}
func (r *rd) i32() int32 { return int32(r.u32()) }
func (r *rd) u64() uint64 {
	if !r.need(8) {
		return 0
	}
	r.off += 8
	return binary.LittleEndian.Uint64(r.b[r.off-8:])
}
func (r *rd) bytes(n int) []byte {
	if n < 0 || !r.need(n) {
		r.err = true
		return nil
	}
	r.off += n
	return r.b[r.off-n : r.off]
}

// rect reads a SpiceRect (top, left, bottom, right).
func (r *rd) rect() image.Rectangle {
	t, l, b, rr := r.i32(), r.i32(), r.i32(), r.i32()
	return image.Rect(int(l), int(t), int(rr), int(b))
}

// base reads a DisplayBase: surface, box and clip rectangles (nil
// means no clipping).
func (r *rd) base() (surface uint32, box image.Rectangle, clip []image.Rectangle) {
	surface = r.u32()
	box = r.rect()
	clip = r.clip()
	return
}

func (r *rd) clip() []image.Rectangle {
	if r.u8() != 1 { // RECTS
		return nil
	}
	n := int(r.u32())
	if n > 10000 {
		r.err = true
		return nil
	}
	clip := make([]image.Rectangle, 0, n+1)
	for range n {
		clip = append(clip, r.rect())
	}
	if len(clip) == 0 {
		clip = append(clip, image.Rectangle{}) // clipped away entirely
	}
	return clip
}

// drawRects returns box intersected with the clip rectangles.
func drawRects(box image.Rectangle, clip []image.Rectangle, bounds image.Rectangle) []image.Rectangle {
	box = box.Intersect(bounds)
	if clip == nil {
		if box.Empty() {
			return nil
		}
		return []image.Rectangle{box}
	}
	var out []image.Rectangle
	for _, c := range clip {
		if r := box.Intersect(c); !r.Empty() {
			out = append(out, r)
		}
	}
	return out
}

// target runs fn on surface id's canvas: the shared screen for the
// primary surface (recording the returned damage), or an off-screen
// surface.
func (dp *display) target(id uint32, fn func(c *canvas) []image.Rectangle) {
	if id != dp.primary {
		if c := dp.surfaces[id]; c != nil {
			fn(c)
		}
		return
	}
	dp.s.screen.Update(func(f *rdp.Frame) ([]image.Rectangle, bool) {
		if f.Pix == nil {
			return nil, false
		}
		c := &canvas{w: f.Width, h: f.Height, stride: f.Stride, pix: f.Pix}
		return fn(c), false
	})
}

func (dp *display) handle(typ uint16, body []byte) error {
	r := &rd{b: body}
	switch typ {
	case msgDisplaySurfaceCreate:
		id, w, h := r.u32(), int(r.u32()), int(r.u32())
		r.u32() // format
		flags := r.u32()
		if r.err || w <= 0 || h <= 0 || w > 16384 || h > 16384 {
			return errors.New("spice: bad surface_create")
		}
		if flags&surfaceFlagPrimary != 0 {
			dp.primary = id
			dp.s.screen.Update(func(f *rdp.Frame) ([]image.Rectangle, bool) {
				*f = rdp.Frame{Width: w, Height: h, Stride: w * 4, Pix: make([]byte, w*h*4)}
				return nil, true
			})
		} else {
			dp.surfaces[id] = newCanvas(w, h)
		}
	case msgDisplaySurfaceDestroy:
		delete(dp.surfaces, r.u32())
	case msgDisplayDrawCopy, msgDisplayDrawOpaque, msgDisplayDrawBlend:
		surface, box, clip := r.base()
		src := dp.image(r, int(r.u32()))
		area := r.rect()
		rop := r.u16()
		if r.err {
			return errors.New("spice: short draw_copy")
		}
		if src == nil {
			return nil
		}
		dp.target(surface, func(c *canvas) []image.Rectangle {
			rects := drawRects(box, clip, c.bounds())
			for _, rr := range rects {
				blit(c, rr, box, src, area, rop&ropInversSrc != 0)
			}
			return rects
		})
	case msgDisplayDrawFill:
		surface, box, clip := r.base()
		var color uint32
		switch r.u8() { // brush type
		case 1: // solid
			color = r.u32()
		case 2: // pattern: approximate with black
			r.u32()
			r.i32()
			r.i32()
			dp.warnOnce("pattern fills are drawn as black")
		}
		rop := r.u16()
		if r.err {
			return errors.New("spice: short draw_fill")
		}
		dp.target(surface, func(c *canvas) []image.Rectangle {
			rects := drawRects(box, clip, c.bounds())
			for _, rr := range rects {
				fill(c, rr, color, rop)
			}
			return rects
		})
	case msgDisplayDrawBlackness, msgDisplayDrawWhiteness, msgDisplayDrawInvers:
		surface, box, clip := r.base()
		rop := uint16(ropBlackness)
		if typ == msgDisplayDrawWhiteness {
			rop = ropWhiteness
		} else if typ == msgDisplayDrawInvers {
			rop = ropOpInvers
		}
		dp.target(surface, func(c *canvas) []image.Rectangle {
			rects := drawRects(box, clip, c.bounds())
			for _, rr := range rects {
				fill(c, rr, 0, rop)
			}
			return rects
		})
	case msgDisplayCopyBits:
		surface, box, clip := r.base()
		sx, sy := int(r.i32()), int(r.i32())
		if r.err {
			return errors.New("spice: short copy_bits")
		}
		dp.target(surface, func(c *canvas) []image.Rectangle {
			copyBits(c, box, image.Pt(sx, sy))
			return drawRects(box, clip, c.bounds())
		})
	case msgDisplayInvalList:
		n := int(r.u16())
		for range n {
			r.u8()
			delete(dp.cache, r.u64())
		}
	case msgDisplayInvalAllPix:
		clear(dp.cache)
	case msgDisplayReset:
		clear(dp.cache)
		clear(dp.palettes)
	case msgDisplayInvalAllPalettes:
		clear(dp.palettes)
	case msgDisplayStreamCreate:
		surface := r.u32()
		id := r.u32()
		flags := r.u8()
		codec := r.u8()
		r.u64() // stamp
		r.u32()
		r.u32()
		r.u32()
		r.u32() // stream and source sizes
		dest := r.rect()
		clip := r.clip()
		if r.err {
			return errors.New("spice: short stream_create")
		}
		if codec != 1 {
			dp.warnOnce("unsupported video codec %d", codec)
		}
		dp.streams[id] = &stream{surface: surface, flags: flags, dest: dest, clip: clip}
	case msgDisplayStreamClip:
		id := r.u32()
		if s := dp.streams[id]; s != nil {
			s.clip = r.clip()
		}
	case msgDisplayStreamDestroy:
		delete(dp.streams, r.u32())
	case msgDisplayStreamDestroyAll:
		clear(dp.streams)
	case msgDisplayStreamData, msgDisplayStreamDataSized:
		id := r.u32()
		r.u32() // multimedia time
		s := dp.streams[id]
		if typ == msgDisplayStreamDataSized {
			r.u32()
			r.u32()
			dest := r.rect()
			if s != nil {
				s.dest = dest
			}
		}
		data := r.bytes(int(r.u32()))
		if r.err || s == nil {
			return nil
		}
		img, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			dp.warnOnce("decoding video frame: %v", err)
			return nil
		}
		src := toCanvas(img)
		if s.flags&streamFlagTopDown == 0 {
			flipRows(src)
		}
		dp.target(s.surface, func(c *canvas) []image.Rectangle {
			rects := drawRects(s.dest, s.clip, c.bounds())
			for _, rr := range rects {
				blit(c, rr, s.dest, src, src.bounds(), false)
			}
			return rects
		})
	case msgDisplayMode, msgDisplayMonitorsConfig, msgDisplayMark:
		// The surface messages carry what we need.
	default:
		dp.warnOnce("ignoring display message %d", typ)
	}
	return nil
}

// image decodes the Image at offset off of the message body (0 means
// none) to a canvas.
func (dp *display) image(msg *rd, off int) *canvas {
	if off == 0 {
		return nil
	}
	r := &rd{b: msg.b, off: off}
	id := r.u64()
	typ := r.u8()
	flags := r.u8()
	w, h := int(r.u32()), int(r.u32())
	if r.err || w <= 0 || h <= 0 || w > 16384 || h > 16384 {
		return nil
	}
	var c *canvas
	switch typ {
	case imgFromCache, imgFromCacheLossless:
		c = dp.cache[id]
		if c == nil {
			dp.warnOnce("image %#x not in cache", id)
		}
		return c
	case imgBitmap:
		c = dp.bitmap(r, msg)
	case imgJPEG:
		data := r.bytes(int(r.u32()))
		img, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			dp.warnOnce("decoding JPEG image: %v", err)
			return nil
		}
		c = toCanvas(img)
	case imgSurface:
		c = dp.surfaces[r.u32()]
	default:
		dp.warnOnce("unsupported image compression type %d (configure QEMU with -spice image-compression=off)", typ)
		return nil
	}
	if c != nil && flags&imgFlagCacheMe != 0 {
		dp.cache[id] = c
	}
	return c
}

func (dp *display) bitmap(r *rd, msg *rd) *canvas {
	format := r.u8()
	flags := r.u8()
	w, h, stride := int(r.u32()), int(r.u32()), int(r.u32())
	var pal []uint32
	if flags&bmpFlagPalFromCache != 0 {
		pal = dp.palettes[r.u64()]
	} else if po := int(r.u32()); po != 0 {
		pr := &rd{b: msg.b, off: po}
		unique := pr.u64()
		n := int(pr.u16())
		for range n {
			pal = append(pal, pr.u32())
		}
		if !pr.err && unique != 0 {
			dp.palettes[unique] = pal
		}
	}
	data := r.bytes(stride * h)
	if r.err || w <= 0 || h <= 0 {
		return nil
	}
	c := newCanvas(w, h)
	for y := range h {
		sy := h - 1 - y // bitmaps are bottom-up unless flagged
		if flags&bmpFlagTopDown != 0 {
			sy = y
		}
		src := data[sy*stride:]
		dst := c.pix[y*c.stride:]
		switch format {
		case bmp32Bit, bmpRGBA:
			copy(dst[:w*4], src[:w*4])
		case bmp24Bit:
			for x := range w {
				dst[x*4], dst[x*4+1], dst[x*4+2], dst[x*4+3] = src[x*3], src[x*3+1], src[x*3+2], 0xFF
			}
		case bmp16Bit: // x555
			for x := range w {
				v := binary.LittleEndian.Uint16(src[x*2:])
				dst[x*4] = byte(v&0x1F) << 3
				dst[x*4+1] = byte(v>>5&0x1F) << 3
				dst[x*4+2] = byte(v>>10&0x1F) << 3
			}
		case bmp8Bit, bmp4BitLE, bmp4BitBE, bmp1BitLE, bmp1BitBE:
			for x := range w {
				var idx int
				switch format {
				case bmp8Bit:
					idx = int(src[x])
				case bmp4BitBE, bmp4BitLE:
					b := src[x/2]
					if (x%2 == 0) == (format == bmp4BitBE) {
						idx = int(b >> 4)
					} else {
						idx = int(b & 0xF)
					}
				default:
					b := src[x/8]
					if format == bmp1BitBE {
						idx = int(b >> (7 - x%8) & 1)
					} else {
						idx = int(b >> (x % 8) & 1)
					}
				}
				var v uint32
				if idx < len(pal) {
					v = pal[idx]
				}
				binary.LittleEndian.PutUint32(dst[x*4:], v)
			}
		default:
			dp.warnOnce("unsupported bitmap format %d", format)
			return nil
		}
	}
	return c
}

// blit copies the part of src's area that maps onto clipped (a part of
// box) into dst, scaling if area and box differ in size.
func blit(dst *canvas, clipped, box image.Rectangle, src *canvas, area image.Rectangle, invert bool) {
	aw, ah := area.Dx(), area.Dy()
	bw, bh := box.Dx(), box.Dy()
	if aw <= 0 || ah <= 0 || bw <= 0 || bh <= 0 {
		return
	}
	scaled := aw != bw || ah != bh
	for y := clipped.Min.Y; y < clipped.Max.Y; y++ {
		sy := area.Min.Y + (y - box.Min.Y)
		if scaled {
			sy = area.Min.Y + (y-box.Min.Y)*ah/bh
		}
		if sy < 0 || sy >= src.h {
			continue
		}
		drow := dst.pix[y*dst.stride:]
		srow := src.pix[sy*src.stride:]
		if !scaled && !invert {
			sx := area.Min.X + (clipped.Min.X - box.Min.X)
			n := clipped.Dx()
			if sx < 0 || sx+n > src.w {
				continue
			}
			copy(drow[clipped.Min.X*4:clipped.Max.X*4], srow[sx*4:(sx+n)*4])
			continue
		}
		for x := clipped.Min.X; x < clipped.Max.X; x++ {
			sx := area.Min.X + (x-box.Min.X)*aw/bw
			if sx < 0 || sx >= src.w {
				continue
			}
			p := srow[sx*4 : sx*4+4]
			d := drow[x*4 : x*4+4]
			if invert {
				d[0], d[1], d[2] = ^p[0], ^p[1], ^p[2]
			} else {
				copy(d, p)
			}
		}
	}
}

func fill(c *canvas, r image.Rectangle, color uint32, rop uint16) {
	var px [4]byte
	binary.LittleEndian.PutUint32(px[:], color)
	switch {
	case rop&ropBlackness != 0:
		px = [4]byte{}
	case rop&ropWhiteness != 0:
		px = [4]byte{0xFF, 0xFF, 0xFF, 0xFF}
	}
	for y := r.Min.Y; y < r.Max.Y; y++ {
		row := c.pix[y*c.stride:]
		for x := r.Min.X; x < r.Max.X; x++ {
			d := row[x*4 : x*4+4]
			switch {
			case rop&ropOpInvers != 0:
				d[0], d[1], d[2] = ^d[0], ^d[1], ^d[2]
			case rop&ropOpXor != 0:
				d[0] ^= px[0]
				d[1] ^= px[1]
				d[2] ^= px[2]
			default:
				copy(d, px[:])
			}
		}
	}
}

// copyBits copies the area of box's size at src to box, within c.
func copyBits(c *canvas, box image.Rectangle, src image.Point) {
	box = box.Intersect(c.bounds())
	dx, dy := src.X-box.Min.X, src.Y-box.Min.Y
	w := box.Dx()
	if w <= 0 {
		return
	}
	rows := make([]int, 0, box.Dy())
	for y := box.Min.Y; y < box.Max.Y; y++ {
		rows = append(rows, y)
	}
	if dy < 0 { // moving down: copy bottom rows first
		for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
			rows[i], rows[j] = rows[j], rows[i]
		}
	}
	for _, y := range rows {
		sy := y + dy
		sx := box.Min.X + dx
		if sy < 0 || sy >= c.h || sx < 0 || sx+w > c.w {
			continue
		}
		copy(c.pix[y*c.stride+box.Min.X*4:y*c.stride+box.Max.X*4], c.pix[sy*c.stride+sx*4:sy*c.stride+(sx+w)*4])
	}
}

func toCanvas(img image.Image) *canvas {
	b := img.Bounds()
	rgba := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(rgba, rgba.Bounds(), img, b.Min, draw.Src)
	c := newCanvas(b.Dx(), b.Dy())
	for i := 0; i < len(c.pix); i += 4 {
		c.pix[i], c.pix[i+1], c.pix[i+2], c.pix[i+3] = rgba.Pix[i+2], rgba.Pix[i+1], rgba.Pix[i], 0xFF
	}
	return c
}

func flipRows(c *canvas) {
	tmp := make([]byte, c.stride)
	for y := 0; y < c.h/2; y++ {
		a, b := c.pix[y*c.stride:(y+1)*c.stride], c.pix[(c.h-1-y)*c.stride:(c.h-y)*c.stride]
		copy(tmp, a)
		copy(a, b)
		copy(b, tmp)
	}
}
