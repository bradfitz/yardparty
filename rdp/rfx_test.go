// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"math"
	"math/bits"
	"math/rand/v2"
	"testing"
)

// bitReader reads bits MSB first, returning zeros past the end.
type bitReader struct {
	b   []byte
	pos int // bit position
}

func (r *bitReader) bits(n int) uint32 {
	var v uint32
	for range n {
		var bit uint32
		if r.pos/8 < len(r.b) {
			bit = uint32(r.b[r.pos/8]>>(7-r.pos%8)) & 1
		}
		r.pos++
		v = v<<1 | bit
	}
	return v
}

// getGR decodes a Golomb-Rice code, updating krp like the encoder.
func getGR(r *bitReader, krp *int) uint32 {
	kr := *krp >> rlgrLSGR
	vk := uint32(0)
	for r.bits(1) == 1 {
		vk++
		if vk > 1<<20 {
			panic("runaway GR code")
		}
	}
	v := vk << kr
	if kr > 0 {
		v |= r.bits(kr)
	}
	switch {
	case vk == 0:
		updateParam(krp, -2)
	case vk > 1:
		updateParam(krp, int(vk))
	}
	return v
}

// rlgrDecode is a reference RLGR1/RLGR3 decoder following [MS-RDPRFX]
// 3.1.8.1.7.3.1.
func rlgrDecode(t *testing.T, data []byte, n int, mode int) []int16 {
	r := &bitReader{b: data}
	out := make([]int16, 0, n)
	write := func(v int16) {
		if len(out) < n {
			out = append(out, v)
		}
	}
	k, kp := 1, 1<<rlgrLSGR
	krp := 1 << rlgrLSGR
	for len(out) < n {
		if r.pos > len(data)*8+64 {
			t.Fatalf("decoder ran past the end of the data with %d of %d terms", len(out), n)
		}
		if k > 0 {
			for r.bits(1) == 0 {
				for range 1 << k {
					write(0)
				}
				k = updateParam(&kp, rlgrUpGR)
			}
			if len(out) < n {
				run := int(r.bits(k))
				for range run {
					write(0)
				}
			}
			if len(out) < n {
				sign := r.bits(1)
				mag := int16(getGR(r, &krp) + 1)
				if sign == 1 {
					mag = -mag
				}
				write(mag)
				k = updateParam(&kp, -rlgrDnGR)
			}
		} else if mode == rfxRLGR3 {
			sum := getGR(r, &krp)
			nIdx := bits.Len32(sum)
			val1 := r.bits(nIdx)
			val2 := sum - val1
			switch {
			case val1 != 0 && val2 != 0:
				k = updateParam(&kp, -2*rlgrDqGR)
			case val1 == 0 && val2 == 0:
				k = updateParam(&kp, 2*rlgrUqGR)
			}
			write(fromTwoMagSign(val1))
			write(fromTwoMagSign(val2))
		} else {
			m := getGR(r, &krp)
			if m == 0 {
				write(0)
				k = updateParam(&kp, rlgrUqGR)
			} else {
				v := int16((m + 1) / 2)
				if m%2 == 1 {
					v = -v
				}
				write(v)
				k = updateParam(&kp, -rlgrDqGR)
			}
		}
	}
	return out
}

func fromTwoMagSign(m uint32) int16 {
	v := int16((m + 1) / 2)
	if m%2 == 1 {
		v = -v
	}
	return v
}

func TestRLGRRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	gens := map[string]func(i int) int16{
		"zeros":        func(i int) int16 { return 0 },
		"sparse":       func(i int) int16 { return int16(map[bool]int{true: rng.IntN(9) - 4}[rng.IntN(20) == 0]) },
		"dense":        func(i int) int16 { return int16(rng.IntN(201) - 100) },
		"large":        func(i int) int16 { return int16(rng.IntN(8001) - 4000) },
		"trailing0":    func(i int) int16 { return int16(map[bool]int{true: 5}[i < 100]) },
		"last-nonzero": func(i int) int16 { return int16(map[bool]int{true: -3}[i == 4095]) },
	}
	for name, g := range gens {
		in := make([]int16, 4096)
		for i := range in {
			in[i] = g(i)
		}
		for _, mode := range []int{rfxRLGR1, rfxRLGR3} {
			enc := rlgrEncode(in, mode)
			got := rlgrDecode(t, enc, len(in), mode)
			for i := range in {
				if got[i] != in[i] {
					t.Fatalf("%s mode %d: coefficient %d = %d, want %d", name, mode, i, got[i], in[i])
				}
			}
			t.Logf("%s mode %d: %d bytes", name, mode, len(enc))
		}
	}
}

// rfxDecodeComponent reverses rfxEncodeComponent per [MS-RDPRFX]
// 3.1.8.2, returning samples scaled by 32.
func rfxDecodeComponent(t *testing.T, data []byte, q rfxQuant) [4096]int32 {
	coef := rlgrDecode(t, data, 4096, rfxRLGR3)
	for i := 4033; i < 4096; i++ {
		coef[i] += coef[i-1]
	}
	type band struct{ off, n, q int }
	bands := []band{
		{0, 1024, qHL1}, {1024, 1024, qLH1}, {2048, 1024, qHH1},
		{3072, 256, qHL2}, {3328, 256, qLH2}, {3584, 256, qHH2},
		{3840, 64, qHL3}, {3904, 64, qLH3}, {3968, 64, qHH3},
		{4032, 64, qLL3},
	}
	var c [4096]int32
	for _, b := range bands {
		for i := b.off; i < b.off+b.n; i++ {
			c[i] = int32(coef[i]) << (q[b.q] - 1)
		}
	}
	// Inverse DWT, level 3 to 1.
	ll := append([]int32(nil), c[4032:]...)
	offs := []int{3840, 3072, 0}
	for li, m := range []int{8, 16, 32} {
		off := offs[li]
		hl, lh, hh := c[off:off+m*m], c[off+m*m:off+2*m*m], c[off+2*m*m:off+3*m*m]
		n := 2 * m
		lo := make([]int32, m*n)
		hi := make([]int32, m*n)
		for y := range m {
			idwt1D(ll[y*m:(y+1)*m], hl[y*m:(y+1)*m], lo[y*n:(y+1)*n])
			idwt1D(lh[y*m:(y+1)*m], hh[y*m:(y+1)*m], hi[y*n:(y+1)*n])
		}
		out := make([]int32, n*n)
		lcol, hcol, xcol := make([]int32, m), make([]int32, m), make([]int32, n)
		for x := range n {
			for y := range m {
				lcol[y], hcol[y] = lo[y*n+x], hi[y*n+x]
			}
			idwt1D(lcol, hcol, xcol)
			for y := range n {
				out[y*n+x] = xcol[y]
			}
		}
		ll = out
	}
	var res [4096]int32
	copy(res[:], ll)
	return res
}

// idwt1D is the inverse lifting step from [MS-RDPRFX] 3.1.8.2.4.
func idwt1D(l, h, x []int32) {
	m := len(l)
	for i := range m {
		prev := h[max(i-1, 0)]
		x[2*i] = l[i] - (prev+h[i]+1)>>1
	}
	for i := range m {
		next := x[min(2*i+2, 2*m-2)]
		x[2*i+1] = 2*h[i] + (x[2*i]+next)>>1
	}
}

func TestRFXTileQuality(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	gens := map[string]func(x, y int) [3]int{
		"gradient": func(x, y int) [3]int { return [3]int{x * 4, y * 4, (x + y) * 2} },
		"photo-ish": func(x, y int) [3]int {
			base := 120 + 60*math.Sin(float64(x)/7) + 40*math.Cos(float64(y)/5)
			n := rng.IntN(20)
			return [3]int{int(base) + n, int(base*0.8) + n, int(base*0.5) + n}
		},
		"noise": func(x, y int) [3]int { return [3]int{rng.IntN(256), rng.IntN(256), rng.IntN(256)} },
	}
	for name, g := range gens {
		f := &Frame{Width: 64, Height: 64, Stride: 256, Pix: make([]byte, 64*256)}
		for y := range 64 {
			for x := range 64 {
				c := g(x, y)
				p := f.Pix[y*256+x*4:]
				p[0], p[1], p[2] = clamp8(c[2]), clamp8(c[1]), clamp8(c[0])
			}
		}
		yd, cbd, crd := rfxEncodeTile(f, 0, 0, rfxDefaultQuant)
		yc := rfxDecodeComponent(t, yd, rfxDefaultQuant)
		cb := rfxDecodeComponent(t, cbd, rfxDefaultQuant)
		cr := rfxDecodeComponent(t, crd, rfxDefaultQuant)
		var se float64
		for i := range 4096 {
			Y := float64(yc[i])/32 + 128
			Cb, Cr := float64(cb[i])/32, float64(cr[i])/32
			r := Y + 1.402525*Cr
			gg := Y - 0.343730*Cb - 0.714401*Cr
			b := Y + 1.769905*Cb + 0.000013*Cr
			p := f.Pix[(i/64)*256+(i%64)*4:]
			for _, d := range []float64{r - float64(p[2]), gg - float64(p[1]), b - float64(p[0])} {
				d = math.Max(-255, math.Min(255, d))
				se += d * d
			}
		}
		psnr := 10 * math.Log10(255*255/(se/(4096*3)))
		size := len(yd) + len(cbd) + len(crd)
		t.Logf("%s: %d bytes (%.1f%% of raw), PSNR %.1f dB", name, size, 100*float64(size)/(4096*4), psnr)
		if name != "noise" && psnr < 35 {
			t.Errorf("%s: PSNR %.1f dB too low", name, psnr)
		}
	}
}

func clamp8(v int) byte { return byte(max(0, min(v, 255))) }
