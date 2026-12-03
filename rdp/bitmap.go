// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"bytes"
	"encoding/binary"
	"image"
)

// tileSize is the edge length of the square tiles used for change
// detection and bitmap updates. Encoded 64x64 tiles (at most 12 KiB with
// planar or 24bpp encoding) fit in one fast-path PDU.
const tileSize = 64

// changedTiles compares cur against prev tile by tile and returns the
// rectangles of tiles that differ. If prev is nil or a different size,
// every tile is returned. If cur has valid dirty regions, only tiles
// intersecting them are compared.
func changedTiles(prev, cur *Frame) []image.Rectangle {
	var out []image.Rectangle
	full := prev == nil || prev.Width != cur.Width || prev.Height != cur.Height
	useDirty := !full && cur.DirtyValid
	for ty := 0; ty < cur.Height; ty += tileSize {
		for tx := 0; tx < cur.Width; tx += tileSize {
			r := image.Rect(tx, ty, min(tx+tileSize, cur.Width), min(ty+tileSize, cur.Height))
			if useDirty && !intersectsAny(r, cur.Dirty) {
				continue
			}
			if full || !tileEqual(prev, cur, r) {
				out = append(out, r)
			}
		}
	}
	return out
}

func intersectsAny(r image.Rectangle, rs []image.Rectangle) bool {
	for _, d := range rs {
		if r.Overlaps(d) {
			return true
		}
	}
	return false
}

func tileEqual(a, b *Frame, r image.Rectangle) bool {
	n := r.Dx() * 4
	for y := r.Min.Y; y < r.Max.Y; y++ {
		ao := y*a.Stride + r.Min.X*4
		bo := y*b.Stride + r.Min.X*4
		if !bytes.Equal(a.Pix[ao:ao+n], b.Pix[bo:bo+n]) {
			return false
		}
	}
	return true
}

// bitmapUpdates encodes the rectangle r of f as one or more fast-path
// bitmap updates, splitting it into horizontal strips if its encoding
// would not fit in a single fast-path PDU.
func bitmapUpdates(f *Frame, r image.Rectangle, bpp int, alphaPlane bool) []fastPathUpdate {
	u := bitmapUpdate(f, r, bpp, alphaPlane)
	if len(u.data)+6 <= maxFastPathUpdate || r.Dy() < 2 {
		return []fastPathUpdate{u}
	}
	mid := r.Min.Y + r.Dy()/2
	top := image.Rect(r.Min.X, r.Min.Y, r.Max.X, mid)
	bot := image.Rect(r.Min.X, mid, r.Max.X, r.Max.Y)
	return append(bitmapUpdates(f, top, bpp, alphaPlane), bitmapUpdates(f, bot, bpp, alphaPlane)...)
}

// TS_BITMAP_DATA flags.
const (
	bitmapCompression      = 0x0001
	noBitmapCompressionHdr = 0x0400
)

// bitmapUpdate encodes the rectangle r of f as a fast-path bitmap update
// containing one TS_BITMAP_DATA at the given color depth. 32bpp bitmaps
// are planar-compressed; lower depths are sent uncompressed.
func bitmapUpdate(f *Frame, r image.Rectangle, bpp int, alphaPlane bool) fastPathUpdate {
	w, h := r.Dx(), r.Dy()
	// Clients expect bitmap widths to be a multiple of 4 pixels. Pad the
	// bitmap by repeating the last column; destRight still clips it to
	// the real rectangle.
	bw := (w + 3) &^ 3

	data := make([]byte, 22, 22+bw*h*3)
	binary.LittleEndian.PutUint16(data[0:], 0x0001) // updateType: UPDATETYPE_BITMAP
	binary.LittleEndian.PutUint16(data[2:], 1)      // numberRectangles
	binary.LittleEndian.PutUint16(data[4:], uint16(r.Min.X))
	binary.LittleEndian.PutUint16(data[6:], uint16(r.Min.Y))
	binary.LittleEndian.PutUint16(data[8:], uint16(r.Max.X-1))
	binary.LittleEndian.PutUint16(data[10:], uint16(r.Max.Y-1))
	binary.LittleEndian.PutUint16(data[12:], uint16(bw))
	binary.LittleEndian.PutUint16(data[14:], uint16(h))
	binary.LittleEndian.PutUint16(data[16:], uint16(bpp))

	// Bitmap rows are transmitted bottom-up. srcRow returns the i'th row
	// in transmission order, padded to bw pixels.
	padded := make([]byte, bw*4)
	srcRow := func(i int) []byte {
		y := r.Max.Y - 1 - i
		src := f.Pix[y*f.Stride+r.Min.X*4 : y*f.Stride+r.Max.X*4]
		if bw == w {
			return src
		}
		copy(padded, src)
		for x := w; x < bw; x++ {
			copy(padded[x*4:], src[len(src)-4:])
		}
		return padded
	}

	var flags uint16
	if bpp == 32 {
		flags = bitmapCompression | noBitmapCompressionHdr
		data = planarEncode(data, bw, h, alphaPlane, srcRow)
	} else {
		bytesPP := (bpp + 7) / 8
		rowLen := (bw*bytesPP + 3) &^ 3
		row := make([]byte, rowLen)
		for i := range h {
			src := srcRow(i)
			for x := range bw {
				s := src[x*4:]
				switch bpp {
				case 24:
					row[x*3], row[x*3+1], row[x*3+2] = s[0], s[1], s[2]
				case 16:
					v := uint16(s[2]>>3)<<11 | uint16(s[1]>>2)<<5 | uint16(s[0]>>3)
					binary.LittleEndian.PutUint16(row[x*2:], v)
				}
			}
			data = append(data, row...)
		}
	}
	binary.LittleEndian.PutUint16(data[18:], flags)
	binary.LittleEndian.PutUint16(data[20:], uint16(len(data)-22))
	return fastPathUpdate{code: fpUpdateBitmap, data: data}
}
