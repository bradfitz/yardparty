// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"image"
	"math/rand/v2"
	"testing"
)

func benchFrame() *Frame {
	f := &Frame{Width: 64 * 16, Height: 64 * 8, Stride: 64 * 16 * 4}
	f.Pix = make([]byte, f.Stride*f.Height)
	rng := rand.New(rand.NewPCG(1, 1))
	for i := range f.Pix {
		// Mostly flat UI-like content with some noise.
		if rng.IntN(8) == 0 {
			f.Pix[i] = byte(rng.Uint32())
		} else {
			f.Pix[i] = 0xE0
		}
	}
	return f
}

func BenchmarkPlanarTile(b *testing.B) {
	f := benchFrame()
	r := image.Rect(0, 0, 64, 64)
	b.ReportAllocs()
	for b.Loop() {
		wireToSurfacePlanar(f, r, false)
	}
}

func BenchmarkRFXTile(b *testing.B) {
	f := benchFrame()
	b.ReportAllocs()
	for b.Loop() {
		rfxEncodeTile(f, 0, 0, rfxDefaultQuant)
	}
}

func BenchmarkZGFXPlanarFrame(b *testing.B) {
	f := benchFrame()
	var pdus []byte
	for _, r := range changedTiles(nil, f) {
		pdus = append(pdus, wireToSurfacePlanar(f, r, false)...)
	}
	b.SetBytes(int64(len(pdus)))
	b.ReportAllocs()
	var out int
	for b.Loop() {
		z := newZGFX()
		out = 0
		splitGFX(pdus, func(msg []byte) { out += len(z.segment(msg)) })
	}
	b.ReportMetric(100*float64(out)/float64(len(pdus)), "%size")
}
