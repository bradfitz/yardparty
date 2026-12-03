// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"flag"
	"image"
	"image/color"
	"image/png"
	"os"

	"github.com/bradfitz/yardparty/rdp"
)

var dumpCursor = flag.String("dump-cursor", "", "if non-empty, write the current cursor shape to this PNG file and exit (debugging)")

// writeCursorPNG renders shape over a checkerboard (so transparency and
// inversion are visible) and writes it to file.
func writeCursorPNG(shape *rdp.PointerShape, file string) error {
	const scale = 4
	img := image.NewRGBA(image.Rect(0, 0, shape.Width*scale, shape.Height*scale))
	for y := range shape.Height {
		for x := range shape.Width {
			p := y*shape.Width + x
			var bg uint8 = 0x60
			if (x/4+y/4)%2 == 0 {
				bg = 0xA0
			}
			c := color.RGBA{bg, bg, bg, 0xFF}
			if shape.NoAlpha {
				px := shape.BGRA[p*4:]
				if shape.And[p] == 0 {
					c = color.RGBA{px[2], px[1], px[0], 0xFF}
				} else {
					c = color.RGBA{bg ^ px[2], bg ^ px[1], bg ^ px[0], 0xFF}
				}
			} else if shape.BGRA != nil {
				px := shape.BGRA[p*4:]
				a := int(px[3])
				blend := func(v byte) uint8 { return uint8((int(v)*a + int(bg)*(255-a)) / 255) }
				c = color.RGBA{blend(px[2]), blend(px[1]), blend(px[0]), 0xFF}
			} else {
				and, xor := shape.And[p], shape.Xor[p]
				switch {
				case and == 0 && xor == 0:
					c = color.RGBA{0, 0, 0, 0xFF}
				case and == 0 && xor == 1:
					c = color.RGBA{0xFF, 0xFF, 0xFF, 0xFF}
				case and == 1 && xor == 1:
					c = color.RGBA{0xFF - bg, 0xFF - bg, 0xFF - bg, 0xFF}
				}
			}
			for dy := range scale {
				for dx := range scale {
					img.Set(x*scale+dx, y*scale+dy, c)
				}
			}
		}
	}
	// Mark the hotspot.
	img.Set(shape.HotX*scale, shape.HotY*scale, color.RGBA{0xFF, 0, 0, 0xFF})
	f, err := os.Create(file)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, img)
}
