package rdp

import (
	"bytes"
	"encoding/binary"
	"image"
)

// tileSize is the edge length of the square tiles used for change
// detection and bitmap updates. A 64x64 32bpp tile is 16 KiB, which fits
// in one fast-path PDU.
const tileSize = 64

// changedTiles compares cur against prev tile by tile and returns the
// rectangles of tiles that differ. If prev is nil or a different size,
// every tile is returned.
func changedTiles(prev, cur *Frame) []image.Rectangle {
	var out []image.Rectangle
	full := prev == nil || prev.Width != cur.Width || prev.Height != cur.Height
	for ty := 0; ty < cur.Height; ty += tileSize {
		for tx := 0; tx < cur.Width; tx += tileSize {
			r := image.Rect(tx, ty, min(tx+tileSize, cur.Width), min(ty+tileSize, cur.Height))
			if full || !tileEqual(prev, cur, r) {
				out = append(out, r)
			}
		}
	}
	return out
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

// bitmapUpdate encodes the rectangle r of f as a fast-path bitmap update
// containing one uncompressed TS_BITMAP_DATA at the given color depth.
func bitmapUpdate(f *Frame, r image.Rectangle, bpp int) fastPathUpdate {
	w, h := r.Dx(), r.Dy()
	// Clients expect bitmap widths to be a multiple of 4 pixels. Pad the
	// bitmap; destRight still clips it to the real rectangle.
	bw := (w + 3) &^ 3
	bytesPP := (bpp + 7) / 8
	rowLen := (bw*bytesPP + 3) &^ 3
	data := make([]byte, 0, 22+rowLen*h)
	data = binary.LittleEndian.AppendUint16(data, 0x0001) // updateType: UPDATETYPE_BITMAP
	data = binary.LittleEndian.AppendUint16(data, 1)      // numberRectangles
	data = binary.LittleEndian.AppendUint16(data, uint16(r.Min.X))
	data = binary.LittleEndian.AppendUint16(data, uint16(r.Min.Y))
	data = binary.LittleEndian.AppendUint16(data, uint16(r.Max.X-1))
	data = binary.LittleEndian.AppendUint16(data, uint16(r.Max.Y-1))
	data = binary.LittleEndian.AppendUint16(data, uint16(bw))
	data = binary.LittleEndian.AppendUint16(data, uint16(h))
	data = binary.LittleEndian.AppendUint16(data, uint16(bpp))
	data = binary.LittleEndian.AppendUint16(data, 0) // flags: uncompressed
	data = binary.LittleEndian.AppendUint16(data, uint16(rowLen*h))

	// Uncompressed bitmap rows are stored bottom-up.
	row := make([]byte, rowLen)
	for y := r.Max.Y - 1; y >= r.Min.Y; y-- {
		src := f.Pix[y*f.Stride+r.Min.X*4 : y*f.Stride+r.Max.X*4]
		switch bpp {
		case 32:
			copy(row, src)
			for x := w; x < bw; x++ {
				copy(row[x*4:], src[len(src)-4:])
			}
		case 24:
			for x := range bw {
				s := src[min(x, w-1)*4:]
				row[x*3], row[x*3+1], row[x*3+2] = s[0], s[1], s[2]
			}
		case 16:
			for x := range bw {
				s := src[min(x, w-1)*4:]
				v := uint16(s[2]>>3)<<11 | uint16(s[1]>>2)<<5 | uint16(s[0]>>3)
				binary.LittleEndian.PutUint16(row[x*2:], v)
			}
		}
		data = append(data, row...)
	}
	return fastPathUpdate{code: fpUpdateBitmap, data: data}
}
