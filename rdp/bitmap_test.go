// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"image"
	"math/rand/v2"
	"testing"
)

// TestBitmapUpdateFitsPDU checks that a worst-case (incompressible) tile
// fits in a single fast-path PDU at every supported color depth.
func TestBitmapUpdateFitsPDU(t *testing.T) {
	f := &Frame{Width: 130, Height: 70, Stride: 130 * 4}
	f.Pix = make([]byte, f.Stride*f.Height)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range f.Pix {
		f.Pix[i] = byte(rng.Uint32())
	}
	for _, bpp := range []int{16, 24, 32} {
		for _, alpha := range []bool{false, true} {
			for _, r := range changedTiles(nil, f) {
				for _, u := range bitmapUpdates(f, r, bpp, alpha) {
					if n := len(fastPathPDU(u)); n > maxFastPathUpdate {
						t.Errorf("bpp %d alpha %v tile %v: PDU is %d bytes, max %d", bpp, alpha, r, n, maxFastPathUpdate)
					}
				}
			}
		}
	}
	// Edge tiles have widths that aren't multiples of 4.
	if got := changedTiles(nil, f); got[len(got)-1] != image.Rect(128, 64, 130, 70) {
		t.Errorf("last tile = %v", got[len(got)-1])
	}
}

func TestChangedTilesDirty(t *testing.T) {
	mk := func() *Frame {
		f := &Frame{Width: 200, Height: 100, Stride: 800}
		f.Pix = make([]byte, f.Stride*f.Height)
		return f
	}
	prev, cur := mk(), mk()
	// Change pixels in two tiles, but only report one as dirty.
	cur.Pix[10*cur.Stride+10*4] = 1  // tile (0,0)
	cur.Pix[80*cur.Stride+150*4] = 1 // tile (128,64)
	cur.DirtyValid = true
	cur.Dirty = []image.Rectangle{image.Rect(140, 70, 160, 90)}
	got := changedTiles(prev, cur)
	if len(got) != 1 || got[0] != image.Rect(128, 64, 192, 100) {
		t.Errorf("with dirty rects: %v", got)
	}
	cur.DirtyValid = false
	if got := changedTiles(prev, cur); len(got) != 2 {
		t.Errorf("without dirty rects: %v", got)
	}
}

func TestCloneFrameDirty(t *testing.T) {
	src := &Frame{Width: 10, Height: 10, Stride: 40, Pix: make([]byte, 400)}
	dst := cloneFrame(nil, src)
	src.Pix[5*40+5*4] = 7 // inside the dirty rect
	src.Pix[0] = 9        // outside: must not be copied
	src.DirtyValid = true
	src.Dirty = []image.Rectangle{image.Rect(4, 4, 6, 6)}
	got := cloneFrame(dst, src)
	if got != dst || got.Pix[5*40+5*4] != 7 || got.Pix[0] != 0 {
		t.Errorf("partial clone: dirty byte %d, clean byte %d", got.Pix[5*40+5*4], got.Pix[0])
	}
	src.DirtyValid = false
	if got := cloneFrame(dst, src); got.Pix[0] != 9 {
		t.Error("full clone didn't copy everything")
	}
}

func TestApplyMove(t *testing.T) {
	mk := func() *Frame {
		f := &Frame{Width: 8, Height: 8, Stride: 32, Pix: make([]byte, 256)}
		for y := range 8 {
			for x := range 8 {
				f.Pix[y*32+x*4] = byte(y*8 + x)
			}
		}
		return f
	}
	at := func(f *Frame, x, y int) byte { return f.Pix[y*32+x*4] }
	// Scroll up by 2 (overlapping).
	f := mk()
	f.ApplyMove(Move{Src: image.Pt(0, 2), Dst: image.Rect(0, 0, 8, 6)})
	for y := range 6 {
		if got := at(f, 3, y); got != byte((y+2)*8+3) {
			t.Fatalf("scroll up: (3,%d) = %d", y, got)
		}
	}
	// Scroll down by 2 (overlapping, needs bottom-up copying).
	f = mk()
	f.ApplyMove(Move{Src: image.Pt(0, 0), Dst: image.Rect(0, 2, 8, 8)})
	for y := 2; y < 8; y++ {
		if got := at(f, 3, y); got != byte((y-2)*8+3) {
			t.Fatalf("scroll down: (3,%d) = %d", y, got)
		}
	}
	// Move right by 1 within rows (overlapping horizontally).
	f = mk()
	f.ApplyMove(Move{Src: image.Pt(0, 0), Dst: image.Rect(1, 0, 8, 8)})
	if got := at(f, 7, 4); got != byte(4*8+6) {
		t.Fatalf("move right: (7,4) = %d", got)
	}
}
