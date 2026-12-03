// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"testing"
)

// zgfxDecoder is a reference RDP 8.0 decompressor written from the token
// tables in [MS-RDPEGFX] 3.1.9.1.2.3.
type zgfxDecoder struct {
	hist []byte
}

func (d *zgfxDecoder) decodeSegment(t *testing.T, seg []byte) []byte {
	t.Helper()
	hdr := seg[0]
	data := seg[1:]
	if hdr&0x0F != zgfxTypeRDP8 {
		t.Fatalf("bad bulk header %#x", hdr)
	}
	start := len(d.hist)
	if hdr&zgfxCompressed == 0 {
		d.hist = append(d.hist, data...)
		return d.hist[start:]
	}
	unused := int(data[len(data)-1])
	data = data[:len(data)-1]
	total := len(data)*8 - unused
	r := &bitReader{b: data}
	for r.pos < total {
		if r.bits(1) == 0 {
			d.hist = append(d.hist, byte(r.bits(8)))
			continue
		}
		// Try every token: read bits until a prefix matches.
		code, n := uint32(1), 1
		matched := false
		for !matched && n <= 8 {
			for _, dt := range zgfxDistances {
				if int(dt.prefixLen) == n && dt.prefix == code {
					v := int(r.bits(int(dt.bits)))
					dist := dt.base + v
					if dist == 0 {
						// Unencoded run: 15-bit count, byte aligned.
						cnt := int(r.bits(15))
						r.pos = (r.pos + 7) &^ 7
						for range cnt {
							d.hist = append(d.hist, byte(r.bits(8)))
						}
					} else {
						length := 3
						if r.bits(1) == 1 {
							k := 2
							for r.bits(1) == 1 {
								k++
							}
							length = 1<<k + int(r.bits(k))
						}
						src := len(d.hist) - dist
						if src < 0 {
							t.Fatalf("distance %d beyond history", dist)
						}
						for i := range length {
							d.hist = append(d.hist, d.hist[src+i])
						}
					}
					matched = true
					break
				}
			}
			if matched {
				break
			}
			for b, lc := range zgfxLiteralCode {
				if lc[1] == uint32(n) && lc[1] < 9 && lc[0] == code {
					d.hist = append(d.hist, byte(b))
					matched = true
					break
				}
			}
			if !matched {
				code = code<<1 | r.bits(1)
				n++
			}
		}
		if !matched {
			t.Fatalf("undecodable token %b", code)
		}
	}
	return d.hist[start:]
}

func (d *zgfxDecoder) decode(t *testing.T, msg []byte) []byte {
	t.Helper()
	switch msg[0] {
	case 0xE0:
		return append([]byte(nil), d.decodeSegment(t, msg[1:])...)
	case 0xE1:
		n := int(binary.LittleEndian.Uint16(msg[1:]))
		total := int(binary.LittleEndian.Uint32(msg[3:]))
		r := msg[7:]
		var out []byte
		for range n {
			size := int(binary.LittleEndian.Uint32(r))
			out = append(out, d.decodeSegment(t, r[4:4+size])...)
			r = r[4+size:]
		}
		if len(out) != total {
			t.Fatalf("multipart decoded %d bytes, header says %d", len(out), total)
		}
		return out
	}
	t.Fatalf("bad descriptor %#x", msg[0])
	return nil
}

func TestZGFXRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 8))
	z := newZGFX()
	var d zgfxDecoder
	var prevMsg []byte
	totalIn, totalOut := 0, 0
	for i := range 60 {
		var msg []byte
		switch i % 5 {
		case 0: // repetitive UI-like data
			for range 2000 {
				msg = append(msg, 0xE0, 0xE0, 0xE0, 0x00, byte(rng.IntN(3)))
			}
		case 1: // random (incompressible)
			msg = make([]byte, 3000)
			for j := range msg {
				msg[j] = byte(rng.Uint32())
			}
		case 2: // repeat of an earlier message (cross-message matches)
			msg = append([]byte(nil), prevMsg...)
		case 3: // large multipart
			msg = make([]byte, 200000)
			for j := range msg {
				msg[j] = byte(j / 100 % 7)
			}
		case 4: // all byte values, including short-coded literals
			for j := range 1024 {
				msg = append(msg, byte(j), byte(rng.IntN(256)))
			}
		}
		prevMsg = msg
		enc := z.segment(msg)
		got := d.decode(t, enc)
		if !bytes.Equal(got, msg) {
			t.Fatalf("message %d (kind %d): round trip mismatch (got %d bytes, want %d)", i, i%5, len(got), len(msg))
		}
		totalIn += len(msg)
		totalOut += len(enc)
	}
	t.Logf("compressed %d bytes to %d (%.1f%%)", totalIn, totalOut, 100*float64(totalOut)/float64(totalIn))
}

func TestZGFXMatchLengths(t *testing.T) {
	// Exercise every length bucket with long runs.
	z := newZGFX()
	var d zgfxDecoder
	for _, n := range []int{4, 7, 8, 15, 16, 100, 1000, 5000, 20000, 40000, 65535} {
		msg := append([]byte{byte(n)}, bytes.Repeat([]byte{0xAB}, n)...)
		msg = msg[:min(len(msg), zgfxMaxSegment)]
		got := d.decode(t, z.segment(msg))
		if !bytes.Equal(got, msg) {
			t.Fatalf("run of %d: mismatch", n)
		}
	}
}
