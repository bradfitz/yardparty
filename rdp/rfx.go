// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"encoding/binary"
	"image"
	"math/bits"
)

// This file implements a RemoteFX ([MS-RDPRFX]) encoder, used for
// photographic content where the lossless planar codec compresses
// poorly. Each 64x64 tile is converted to YCbCr, transformed with a
// three-level 5/3 DWT, quantized and RLGR3 entropy coded.
//
// Internally, samples are fixed point with 5 fractional bits (scaled by
// 32), matching common decoders, so the quantization shift for factor q
// is q-1 rather than the spec's q-6.

// rfxQuant holds the quantization factors (6-15) for the ten sub-bands,
// in TS_RFX_CODEC_QUANT order: LL3, LH3, HL3, HH3, LH2, HL2, HH2, LH1,
// HL1, HH1.
type rfxQuant [10]uint8

// rfxDefaultQuant is a good-quality quantization.
var rfxDefaultQuant = rfxQuant{6, 6, 6, 6, 7, 7, 8, 8, 8, 9}

// Sub-band indexes into rfxQuant.
const (
	qLL3, qLH3, qHL3, qHH3, qLH2, qHL2, qHH2, qLH1, qHL1, qHH1 = 0, 1, 2, 3, 4, 5, 6, 7, 8, 9
)

func (q rfxQuant) bytes() []byte {
	return []byte{
		q[qLL3] | q[qLH3]<<4,
		q[qHL3] | q[qHH3]<<4,
		q[qLH2] | q[qHL2]<<4,
		q[qHH2] | q[qLH1]<<4,
		q[qHL1] | q[qHH1]<<4,
	}
}

// rfxEncodeTile encodes the 64x64 tile of f whose top-left corner is at
// (x0, y0), returning the RLGR1-coded Y, Cb and Cr components. Pixels
// outside f repeat the nearest edge pixel.
func rfxEncodeTile(f *Frame, x0, y0 int, q rfxQuant) (yd, cbd, crd []byte) {
	return rfxEncodeTileMode(f, x0, y0, q, rfxRLGR3)
}

// rfxEncodeTileMode is rfxEncodeTile with a choice of RLGR variant.
func rfxEncodeTileMode(f *Frame, x0, y0 int, q rfxQuant, mode int) (yd, cbd, crd []byte) {
	var yc, cb, cr [4096]int32
	for ty := range 64 {
		sy := min(y0+ty, f.Height-1)
		row := f.Pix[sy*f.Stride:]
		for tx := range 64 {
			sx := min(x0+tx, f.Width-1)
			b, g, r := int32(row[sx*4]), int32(row[sx*4+1]), int32(row[sx*4+2])
			// Coefficients scaled by 2^15; results scaled by 32 (2^5),
			// with Y level-shifted down by 128.
			i := ty*64 + tx
			yc[i] = (9798*r + 19235*g + 3736*b - 128<<15 + 1<<9) >> 10
			cb[i] = (-5536*r - 10868*g + 16403*b + 1<<9) >> 10
			cr[i] = (16378*r - 13714*g - 2663*b + 1<<9) >> 10
		}
	}
	return rfxEncodeComponent(&yc, q, mode), rfxEncodeComponent(&cb, q, mode), rfxEncodeComponent(&cr, q, mode)
}

// rfxEncodeComponent transforms, quantizes and entropy codes one tile
// component.
func rfxEncodeComponent(c *[4096]int32, q rfxQuant, mode int) []byte {
	coef := rfxDWT(c)
	// Linearized sub-band layout: HL1 LH1 HH1 (1024 each), HL2 LH2 HH2
	// (256 each), HL3 LH3 HH3 (64 each), LL3 (64).
	type band struct{ off, n, q int }
	bands := []band{
		{0, 1024, qHL1}, {1024, 1024, qLH1}, {2048, 1024, qHH1},
		{3072, 256, qHL2}, {3328, 256, qLH2}, {3584, 256, qHH2},
		{3840, 64, qHL3}, {3904, 64, qLH3}, {3968, 64, qHH3},
		{4032, 64, qLL3},
	}
	var out [4096]int16
	for _, b := range bands {
		shift := uint(q[b.q]) - 1
		half := int32(1) << (shift - 1)
		for i := b.off; i < b.off+b.n; i++ {
			v := coef[i]
			if v >= 0 {
				out[i] = int16((v + half) >> shift)
			} else {
				out[i] = -int16((-v + half) >> shift)
			}
		}
	}
	// Differential coding of LL3.
	for i := 4095; i > 4032; i-- {
		out[i] -= out[i-1]
	}
	return rlgrEncode(out[:], mode)
}

// rfxDWT performs the three-level 2-D DWT of a 64x64 component and
// returns the coefficients in linearized sub-band order.
func rfxDWT(c *[4096]int32) *[4096]int32 {
	var out [4096]int32
	src := c[:]
	n := 64
	off := 0
	for range 3 {
		ll, hl, lh, hh := dwtLevel(src, n)
		m := n / 2
		copy(out[off:], hl)
		copy(out[off+m*m:], lh)
		copy(out[off+2*m*m:], hh)
		off += 3 * m * m
		src, n = ll, m
	}
	copy(out[off:], src) // LL3
	return &out
}

// dwtLevel performs one level of the 2-D DWT on an n x n block: vertical
// filtering, then horizontal. It returns the four n/2 x n/2 sub-bands.
func dwtLevel(src []int32, n int) (ll, hl, lh, hh []int32) {
	m := n / 2
	lo := make([]int32, m*n) // vertical low band, m rows of n
	hi := make([]int32, m*n)
	col := make([]int32, n)
	l := make([]int32, m)
	h := make([]int32, m)
	for x := range n {
		for y := range n {
			col[y] = src[y*n+x]
		}
		dwt1D(col, l, h)
		for y := range m {
			lo[y*n+x] = l[y]
			hi[y*n+x] = h[y]
		}
	}
	ll, hl = make([]int32, m*m), make([]int32, m*m)
	lh, hh = make([]int32, m*m), make([]int32, m*m)
	for y := range m {
		dwt1D(lo[y*n:(y+1)*n], ll[y*m:(y+1)*m], hl[y*m:(y+1)*m])
		dwt1D(hi[y*n:(y+1)*n], lh[y*m:(y+1)*m], hh[y*m:(y+1)*m])
	}
	return ll, hl, lh, hh
}

// dwt1D applies the 5/3 lifting step to x (length 2m), writing the low
// and high coefficients. The boundary is mirrored. The low-pass step is
// the exact inverse of the decoder's even-sample reconstruction
// ([MS-RDPRFX] 3.1.8.2.4), which rounds with +1.
func dwt1D(x, l, h []int32) {
	m := len(l)
	for i := range m {
		next := x[min(2*i+2, 2*m-2)]
		h[i] = (x[2*i+1] - (x[2*i]+next)>>1) >> 1
	}
	for i := range m {
		prev := h[max(i-1, 0)]
		l[i] = x[2*i] + (prev+h[i]+1)>>1
	}
}

// Golomb-Rice/run-length adaptation constants ([MS-RDPRFX] 3.1.8.1.7.3).
const (
	rlgrKPMax = 80
	rlgrLSGR  = 3
	rlgrUpGR  = 4
	rlgrDnGR  = 6
	rlgrUqGR  = 3
	rlgrDqGR  = 3
)

type bitWriter struct {
	b    []byte
	cur  uint64
	ncur uint
}

func (w *bitWriter) bits(n uint, v uint32) {
	for n > 0 {
		take := min(n, 32)
		w.cur = w.cur<<take | uint64(v>>(n-take))&(1<<take-1)
		w.ncur += take
		n -= take
		for w.ncur >= 8 {
			w.b = append(w.b, byte(w.cur>>(w.ncur-8)))
			w.ncur -= 8
		}
	}
}

func (w *bitWriter) repeat(n uint, bit uint32) {
	for n > 0 {
		k := min(n, 32)
		v := uint32(0)
		if bit != 0 {
			v = uint32(1<<k - 1)
		}
		w.bits(k, v)
		n -= k
	}
}

func (w *bitWriter) flush() []byte {
	if w.ncur > 0 {
		w.b = append(w.b, byte(w.cur<<(8-w.ncur)))
		w.ncur = 0
	}
	return w.b
}

func updateParam(p *int, delta int) int {
	*p = max(0, min(*p+delta, rlgrKPMax))
	return *p >> rlgrLSGR
}

func codeGR(w *bitWriter, krp *int, val uint32) {
	kr := uint(*krp >> rlgrLSGR)
	vk := val >> kr
	w.repeat(uint(vk), 1)
	w.bits(1, 0)
	if kr > 0 {
		w.bits(kr, val&(1<<kr-1))
	}
	switch {
	case vk == 0:
		updateParam(krp, -2)
	case vk > 1:
		updateParam(krp, int(vk))
	}
}

// RLGR variants, as used in the context and tileset properties (et).
const (
	rfxRLGR1 = 0x01
	rfxRLGR3 = 0x04
)

func twoMagSign(v int) uint32 {
	if v < 0 {
		return uint32(-2*v - 1)
	}
	return uint32(2 * v)
}

// rlgrEncode entropy codes coefficients with RLGR1 or RLGR3
// ([MS-RDPRFX] 3.1.8.1.7.3.2). Microsoft clients' GFX RemoteFX decoder
// requires RLGR3.
func rlgrEncode(in []int16, mode int) []byte {
	w := &bitWriter{b: make([]byte, 0, 1024)}
	k, kp := 1, 1<<rlgrLSGR
	krp := 1 << rlgrLSGR
	i := 0
	for i < len(in) {
		if k > 0 {
			// Run-length mode: a run of zeros, then a nonzero value.
			zeros := 0
			for i < len(in) && in[i] == 0 {
				zeros++
				i++
			}
			for runmax := 1 << k; zeros >= runmax; runmax = 1 << k {
				w.bits(1, 0)
				zeros -= runmax
				k = updateParam(&kp, rlgrUpGR)
			}
			w.bits(1, 1)
			w.bits(uint(k), uint32(zeros))
			if i == len(in) {
				// The run reached the end; the decoder stops here.
				break
			}
			v := int(in[i])
			i++
			mag := v
			sign := uint32(0)
			if v < 0 {
				mag, sign = -v, 1
			}
			w.bits(1, sign)
			codeGR(w, &krp, uint32(mag-1))
			k = updateParam(&kp, -rlgrDnGR)
		} else if mode == rfxRLGR1 {
			// Golomb-Rice mode: 2*magnitude - sign.
			twoMs := twoMagSign(int(in[i]))
			i++
			codeGR(w, &krp, twoMs)
			if twoMs == 0 {
				k = updateParam(&kp, rlgrUqGR)
			} else {
				k = updateParam(&kp, -rlgrDqGR)
			}
		} else {
			// RLGR3 Golomb-Rice mode: code the sum of the next two
			// values, then the first in as many bits as the sum needs.
			// A missing final value counts as zero; the decoder drops it.
			twoMs1 := twoMagSign(int(in[i]))
			i++
			var twoMs2 uint32
			if i < len(in) {
				twoMs2 = twoMagSign(int(in[i]))
				i++
			}
			sum := twoMs1 + twoMs2
			codeGR(w, &krp, sum)
			w.bits(uint(bits.Len32(sum)), twoMs1)
			switch {
			case twoMs1 != 0 && twoMs2 != 0:
				k = updateParam(&kp, -2*rlgrDqGR)
			case twoMs1 == 0 && twoMs2 == 0:
				k = updateParam(&kp, 2*rlgrUqGR)
			}
		}
	}
	return w.flush()
}

// RemoteFX message block types.
const (
	wbtSync          = 0xCCC0
	wbtCodecVersions = 0xCCC1
	wbtChannels      = 0xCCC2
	wbtContext       = 0xCCC3
	wbtFrameBegin    = 0xCCC4
	wbtFrameEnd      = 0xCCC5
	wbtRegion        = 0xCCC6
	wbtExtension     = 0xCCC7
	cbtTileset       = 0xCAC2
	cbtTile          = 0xCAC3
)

// rfxMessage builds a complete RemoteFX message (headers and one frame)
// for the 64-pixel-aligned tiles at tiles (top-left corners, relative to
// the message origin), drawn from f at (originX+x, originY+y). rects are
// the region to update, also relative to the origin. width and height
// are the channel (destination) size.
func rfxMessage(f *Frame, originX, originY, width, height int, tiles []image.Point, rects []image.Rectangle, frameIdx uint32, q rfxQuant) []byte {
	w := &writer{}
	block := func(typ uint16, body func()) {
		start := w.len()
		w.u16(typ)
		w.u32(0)
		body()
		binary.LittleEndian.PutUint32(w.b[start+2:], uint32(w.len()-start))
	}
	channelBlock := func(typ uint16, body func()) {
		block(typ, func() {
			w.u8(1) // codecId
			w.u8(0) // channelId
			body()
		})
	}
	// Header messages. mstsc requires them in every message.
	{
		block(wbtSync, func() {
			w.u32(0xCACCACCA)
			w.u16(0x0100)
		})
		block(wbtCodecVersions, func() {
			w.u8(1) // numCodecs
			w.u8(1) // codecId
			w.u16(0x0100)
		})
		block(wbtChannels, func() {
			w.u8(1) // numChannels
			w.u8(0) // channelId
			w.u16(uint16(width))
			w.u16(uint16(height))
		})
		block(wbtContext, func() {
			w.u8(1)    // codecId
			w.u8(0xFF) // channelId
			w.u8(0)    // ctxId
			w.u16(64)  // tileSize
			// properties: flags=0 (video mode), cct=ICT(1), xft=DWT_53_A(1),
			// et=RLGR3, qt=SCALAR(1).
			w.u16(1<<3 | 1<<5 | rfxRLGR3<<9 | 1<<13)
		})
	}
	channelBlock(wbtFrameBegin, func() {
		w.u32(frameIdx)
		w.u16(1) // numRegions
	})
	channelBlock(wbtRegion, func() {
		w.u8(1) // regionFlags: lrf
		w.u16(uint16(len(rects)))
		for _, r := range rects {
			w.u16(uint16(r.Min.X))
			w.u16(uint16(r.Min.Y))
			w.u16(uint16(r.Dx()))
			w.u16(uint16(r.Dy()))
		}
		w.u16(0xCAC1) // regionType
		w.u16(1)      // numTilesets
	})
	channelBlock(wbtExtension, func() {
		w.u16(cbtTileset)
		w.u16(0) // idx
		// properties: lt=1, flags=0, cct=1, xft=1, et=RLGR3, qt=1.
		w.u16(1 | 1<<4 | 1<<6 | rfxRLGR3<<10 | 1<<14)
		w.u8(1)  // numQuant
		w.u8(64) // tileSize
		w.u16(uint16(len(tiles)))
		sizeAt := w.len()
		w.u32(0) // tilesDataSize
		w.bytes(q.bytes())
		tilesStart := w.len()
		for _, t := range tiles {
			yd, cbd, crd := rfxEncodeTile(f, originX+t.X, originY+t.Y, q)
			block(cbtTile, func() {
				w.u8(0) // quantIdxY
				w.u8(0) // quantIdxCb
				w.u8(0) // quantIdxCr
				w.u16(uint16(t.X / 64))
				w.u16(uint16(t.Y / 64))
				w.u16(uint16(len(yd)))
				w.u16(uint16(len(cbd)))
				w.u16(uint16(len(crd)))
				w.bytes(yd)
				w.bytes(cbd)
				w.bytes(crd)
			})
		}
		binary.LittleEndian.PutUint32(w.b[sizeAt:], uint32(w.len()-tilesStart))
	})
	channelBlock(wbtFrameEnd, func() {})
	return w.b
}

// Progressive codec ([MS-RDPEGFX] 2.2.4.2) block types.
const (
	pbtSync       = 0xCCC0
	pbtFrameBegin = 0xCCC1
	pbtFrameEnd   = 0xCCC2
	pbtContext    = 0xCCC3
	pbtRegion     = 0xCCC4
	pbtTileSimple = 0xCCC5
)

// progressiveQuantBytes encodes q as an RFX_COMPONENT_CODEC_QUANT,
// whose band order (LL3, HL3, LH3, HH3, HL2, LH2, HH2, HL1, LH1, HH1)
// differs from TS_RFX_CODEC_QUANT.
func progressiveQuantBytes(q rfxQuant) []byte {
	return []byte{
		q[qLL3] | q[qHL3]<<4,
		q[qLH3] | q[qHH3]<<4,
		q[qHL2] | q[qLH2]<<4,
		q[qHH2] | q[qHL1]<<4,
		q[qLH1] | q[qHH1]<<4,
	}
}

// progressiveMessage builds an RFX_PROGRESSIVE_BITMAP_STREAM with one
// frame containing the 64x64 tiles at tiles (absolute surface
// positions) as non-progressive (simple) tiles, updating region rects.
// It uses the original DWT (no Reduce-Extrapolate) and no sub-band
// diffing, so each tile is the RemoteFX encoding with RLGR1.
func progressiveMessage(f *Frame, tiles []image.Point, rects []image.Rectangle, frameIdx uint32, q rfxQuant) []byte {
	type enc struct{ y, cb, cr []byte }
	encs := make([]enc, len(tiles))
	parallelFor(len(tiles), func(i int) {
		y, cb, cr := rfxEncodeTileMode(f, tiles[i].X, tiles[i].Y, q, rfxRLGR1)
		encs[i] = enc{y, cb, cr}
	})
	w := &writer{}
	block := func(typ uint16, body func()) {
		start := w.len()
		w.u16(typ)
		w.u32(0)
		body()
		binary.LittleEndian.PutUint32(w.b[start+2:], uint32(w.len()-start))
	}
	block(pbtSync, func() {
		w.u32(0xCACCACCA)
		w.u16(0x0100)
	})
	block(pbtContext, func() {
		w.u8(0)   // ctxId
		w.u16(64) // tileSize
		w.u8(0)   // flags: no sub-band diffing
	})
	block(pbtFrameBegin, func() {
		w.u32(frameIdx)
		w.u16(1) // regionCount
	})
	block(pbtRegion, func() {
		w.u8(64) // tileSize
		w.u16(uint16(len(rects)))
		w.u8(1) // numQuant
		w.u8(0) // numProgQuant
		w.u8(0) // flags: original DWT
		w.u16(uint16(len(tiles)))
		sizeAt := w.len()
		w.u32(0) // tileDataSize
		for _, r := range rects {
			w.u16(uint16(r.Min.X))
			w.u16(uint16(r.Min.Y))
			w.u16(uint16(r.Dx()))
			w.u16(uint16(r.Dy()))
		}
		w.bytes(progressiveQuantBytes(q))
		tilesStart := w.len()
		for i, t := range tiles {
			e := encs[i]
			block(pbtTileSimple, func() {
				w.u8(0) // quantIdxY
				w.u8(0) // quantIdxCb
				w.u8(0) // quantIdxCr
				w.u16(uint16(t.X / 64))
				w.u16(uint16(t.Y / 64))
				w.u8(0) // flags
				w.u16(uint16(len(e.y)))
				w.u16(uint16(len(e.cb)))
				w.u16(uint16(len(e.cr)))
				w.u16(0) // tailLen
				w.bytes(e.y)
				w.bytes(e.cb)
				w.bytes(e.cr)
			})
		}
		binary.LittleEndian.PutUint32(w.b[sizeAt:], uint32(w.len()-tilesStart))
	})
	block(pbtFrameEnd, func() {})
	return w.b
}
