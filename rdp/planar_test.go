// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"testing"
)

// planarDecode is a reference decoder for the subset of the RDP 6.0
// bitmap stream that planarEncode produces. It returns the decoded R, G
// and B planes concatenated.
func planarDecode(t *testing.T, b []byte, width, height int) []byte {
	t.Helper()
	if len(b) == 0 {
		t.Fatal("empty stream")
	}
	hdr := b[0]
	b = b[1:]
	if hdr&0x0F != 0 {
		t.Fatalf("unexpected format header %#x", hdr)
	}
	planes := 4
	if hdr&planarNoAlpha != 0 {
		planes = 3
	}
	n := width * height
	out := make([]byte, 0, planes*n)
	defer func() {
		// Check the alpha plane, if any, and strip it.
		if planes == 4 && len(out) == 4*n {
			for i, v := range out[:n] {
				if v != 0xFF {
					t.Fatalf("alpha[%d] = %#x, want 0xff", i, v)
				}
			}
		}
	}()
	if hdr&planarRLE == 0 {
		if len(b) != planes*n+1 {
			t.Fatalf("raw stream length %d, want %d", len(b), planes*n+1)
		}
		out = append(out, b[:planes*n]...)
		return out[(planes-3)*n:]
	}
	for range planes {
		var prev []byte
		for i := range height {
			line := make([]byte, 0, width)
			var last byte
			for len(line) < width {
				if len(b) == 0 {
					t.Fatalf("stream truncated at scanline %d", i)
				}
				ctrl := b[0]
				b = b[1:]
				run := int(ctrl & 0x0F)
				nraw := int(ctrl >> 4)
				switch run {
				case 1:
					run, nraw = 16+nraw, 0
				case 2:
					run, nraw = 32+nraw, 0
				}
				if nraw > len(b) {
					t.Fatalf("raw bytes past end of stream")
				}
				line = append(line, b[:nraw]...)
				b = b[nraw:]
				if len(line) > 0 {
					last = line[len(line)-1]
				}
				for range run {
					line = append(line, last)
				}
			}
			if len(line) != width {
				t.Fatalf("scanline %d decoded to %d bytes, want %d", i, len(line), width)
			}
			if prev != nil {
				for x, v := range line {
					var d int
					if v&1 != 0 {
						d = -(int(v>>1) + 1)
					} else {
						d = int(v >> 1)
					}
					line[x] = byte(int(prev[x]) + d)
				}
			}
			out = append(out, line...)
			prev = line
		}
	}
	if len(b) != 0 {
		t.Fatalf("%d trailing bytes", len(b))
	}
	return out[(planes-3)*n:]
}

func TestPlanarRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	type gen func(x, y int) [3]byte
	gens := map[string]gen{
		"solid":  func(x, y int) [3]byte { return [3]byte{10, 200, 30} },
		"random": func(x, y int) [3]byte { return [3]byte{byte(rng.Uint32()), byte(rng.Uint32()), byte(rng.Uint32())} },
		"gradient": func(x, y int) [3]byte {
			return [3]byte{byte(x * 4), byte(y * 4), byte(x + y)}
		},
		"stripes": func(x, y int) [3]byte {
			if (x/3)%2 == 0 {
				return [3]byte{255, 255, 255}
			}
			return [3]byte{0, 0, 0}
		},
		"text-ish": func(x, y int) [3]byte {
			if rng.IntN(20) == 0 {
				return [3]byte{0, 0, 0}
			}
			return [3]byte{250, 250, 250}
		},
	}
	sizes := [][2]int{{1, 1}, {4, 4}, {64, 64}, {17, 5}, {64, 1}, {1, 64}, {48, 33}, {100, 3}}
	for name, g := range gens {
		for _, sz := range sizes {
			for _, alpha := range []bool{false, true} {
				w, h := sz[0], sz[1]
				t.Run(fmt.Sprintf("%s/%dx%d/alpha=%v", name, w, h, alpha), func(t *testing.T) {
					rows := make([][]byte, h)
					want := make([]byte, 3*w*h)
					for y := range h {
						rows[y] = make([]byte, 4*w)
						for x := range w {
							c := g(x, y)
							rows[y][x*4+0] = c[2] // B
							rows[y][x*4+1] = c[1] // G
							rows[y][x*4+2] = c[0] // R
							rows[y][x*4+3] = 0xFF
							want[0*w*h+y*w+x] = c[0]
							want[1*w*h+y*w+x] = c[1]
							want[2*w*h+y*w+x] = c[2]
						}
					}
					enc := planarEncode(nil, w, h, alpha, func(i int) []byte { return rows[i] })
					got := planarDecode(t, enc, w, h)
					if !bytes.Equal(got, want) {
						t.Fatalf("round trip mismatch")
					}
					if name == "solid" && w >= 16 && h >= 16 && len(enc) > w*h/3 {
						t.Errorf("solid %dx%d encoded to %d bytes; RLE not effective", w, h, len(enc))
					}
				})
			}
		}
	}
}

func TestPlanarDelta(t *testing.T) {
	for a := range 256 {
		for b := range 256 {
			v := planarDelta(byte(a), byte(b))
			var d int
			if v&1 != 0 {
				d = -(int(v>>1) + 1)
			} else {
				d = int(v >> 1)
			}
			if got := byte(b + d); got != byte(a) {
				t.Fatalf("planarDelta(%d, %d) = %d, decodes to %d", a, b, v, got)
			}
		}
	}
}
