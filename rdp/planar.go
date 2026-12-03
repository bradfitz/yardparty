// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

// This file implements the encoder side of the RDP 6.0 Bitmap Compressed
// Stream ("planar" codec) from [MS-RDPEGDI] 2.2.2.5.1 and 3.1.9, which
// Microsoft clients require for 32bpp bitmap updates.
//
// The encoder splits a bitmap into alpha (always opaque), R, G and B
// planes with no color loss reduction, delta-encodes each scanline
// against the one before it, and run-length encodes the result.

// Planar format header bits.
const (
	planarRLE     = 0x10
	planarNoAlpha = 0x20
)

// planarEncode encodes a width x height BGRX bitmap whose rows are given
// by row(i) for i in [0, height), in transmission order. It appends the
// RDP 6.0 bitmap stream to dst.
//
// If alpha is true, the stream includes an (opaque) alpha plane. That
// costs only a few bytes per scanline, but the macOS Windows App renders
// red and blue swapped without it.
func planarEncode(dst []byte, width, height int, alpha bool, row func(i int) []byte) []byte {
	channels := []int{2, 1, 0} // R, G, B within BGRX
	hdr := byte(planarRLE | planarNoAlpha)
	if alpha {
		channels = []int{-1, 2, 1, 0}
		hdr = planarRLE
	}
	raw := 1 + len(channels)*width*height + 1
	start := len(dst)
	dst = append(dst, hdr)

	plane := make([]byte, width)
	prev := make([]byte, width)
	delta := make([]byte, width)
	for _, ch := range channels {
		for i := range height {
			src := row(i)
			for x := range width {
				if ch < 0 {
					plane[x] = 0xFF
				} else {
					plane[x] = src[x*4+ch]
				}
			}
			if i == 0 {
				dst = rleScanline(dst, plane)
			} else {
				for x := range width {
					delta[x] = planarDelta(plane[x], prev[x])
				}
				dst = rleScanline(dst, delta)
			}
			plane, prev = prev, plane
			if len(dst)-start >= raw {
				return planarEncodeRaw(dst[:start], width, height, alpha, row)
			}
		}
	}
	return dst
}

// planarEncodeRaw encodes the bitmap as uncompressed planes, used when RLE
// does not help.
func planarEncodeRaw(dst []byte, width, height int, alpha bool, row func(i int) []byte) []byte {
	if alpha {
		dst = append(dst, 0)
		for range width * height {
			dst = append(dst, 0xFF)
		}
	} else {
		dst = append(dst, planarNoAlpha)
	}
	for _, ch := range [3]int{2, 1, 0} {
		for i := range height {
			src := row(i)
			for x := range width {
				dst = append(dst, src[x*4+ch])
			}
		}
	}
	return append(dst, 0) // pad byte, present only without RLE
}

// planarDelta encodes cur relative to the value above it as a
// sign-magnitude byte: non-negative deltas d become 2d and negative
// deltas become 2|d|-1.
func planarDelta(cur, above byte) byte {
	d := int8(cur - above)
	if d >= 0 {
		return byte(d) << 1
	}
	return byte(-int(d))<<1 - 1
}

// rleScanline appends the RLE segments for one scanline of a plane.
//
// Each segment is a control byte followed by cRawBytes literal bytes and
// then an implicit run of nRunLength copies of the last byte written
// (or zero at the start of a scanline). The control byte holds
// nRunLength in its low nibble and cRawBytes in its high nibble, except
// that nRunLength values 1 and 2 mean a raw-less run of 16+high nibble
// or 32+high nibble.
func rleScanline(dst, line []byte) []byte {
	n := len(line)
	i := 0
	for i < n {
		k, r := 0, 0
		for {
			var v byte
			if i+k > 0 {
				v = line[i+k-1]
			}
			r = runLen(line[i+k:], v)
			if r >= 3 || k == 15 || i+k == n {
				break
			}
			k++
		}
		if r < 3 {
			r = 0
		}
		var ctrl byte
		if k == 0 && r >= 16 {
			r = min(r, 47)
			if r >= 32 {
				ctrl = 2 | byte(r-32)<<4
			} else {
				ctrl = 1 | byte(r-16)<<4
			}
		} else {
			r = min(r, 15)
			ctrl = byte(r) | byte(k)<<4
		}
		dst = append(dst, ctrl)
		dst = append(dst, line[i:i+k]...)
		i += k + r
	}
	return dst
}

// runLen returns how many leading bytes of b equal v.
func runLen(b []byte, v byte) int {
	for i, c := range b {
		if c != v {
			return i
		}
	}
	return len(b)
}
