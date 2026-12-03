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
