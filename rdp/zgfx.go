// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import "encoding/binary"

// This file implements an RDP 8.0 bulk compressor ("ZGFX",
// [MS-RDPEGFX] 3.1.9.1), which server-to-client graphics pipeline data
// goes through: LZ77 matches against a history of the last 2.5 MB of
// output, Huffman coded with a static token table.

const (
	zgfxMaxSegment = 65535
	zgfxHistory    = 2500000
	zgfxMinMatch   = 3
	zgfxHashBits   = 17
	zgfxCompressed = 0x20 // PACKET_COMPRESSED in the bulk header byte
	zgfxTypeRDP8   = 0x04
)

// zgfxCompressor holds the compression history for one channel; the
// client keeps the matching history, so one compressor must be used for
// all of a channel's messages, in order.
type zgfxCompressor struct {
	hist  []byte  // recent output; hist[i] is the byte at absolute position base+i
	base  int64   // absolute position of hist[0]
	table []int64 // hash of 4 bytes -> absolute position + 1 (0 = empty)
}

func newZGFX() *zgfxCompressor {
	return &zgfxCompressor{table: make([]int64, 1<<zgfxHashBits)}
}

func zgfxHash(b []byte) uint32 {
	return (binary.LittleEndian.Uint32(b) * 2654435761) >> (32 - zgfxHashBits)
}

// literal codes with short encodings: byte -> (bits, length).
var zgfxShortLiterals = map[byte][2]uint32{
	0x00: {0b11000, 5}, 0x01: {0b11001, 5},
	0x02: {0b110100, 6}, 0x03: {0b110101, 6}, 0xFF: {0b110110, 6},
	0x04: {0b1101110, 7}, 0x05: {0b1101111, 7}, 0x06: {0b1110000, 7}, 0x07: {0b1110001, 7},
	0x08: {0b1110010, 7}, 0x09: {0b1110011, 7}, 0x0A: {0b1110100, 7}, 0x0B: {0b1110101, 7},
	0x3A: {0b1110110, 7}, 0x3B: {0b1110111, 7}, 0x3C: {0b1111000, 7}, 0x3D: {0b1111001, 7},
	0x3E: {0b1111010, 7}, 0x3F: {0b1111011, 7}, 0x40: {0b1111100, 7}, 0x80: {0b1111101, 7},
	0x0C: {0b11111100, 8}, 0x38: {0b11111101, 8}, 0x39: {0b11111110, 8}, 0x66: {0b11111111, 8},
}

// zgfxLiteralCode is a 256-entry table of literal encodings.
var zgfxLiteralCode = func() (t [256][2]uint32) {
	for i := range 256 {
		if c, ok := zgfxShortLiterals[byte(i)]; ok {
			t[i] = c
		} else {
			t[i] = [2]uint32{uint32(i), 9} // "0" prefix + 8 bits
		}
	}
	return t
}()

// zgfxDistances lists the match distance tokens: prefix, prefix
// length, value bits and base distance.
var zgfxDistances = []struct {
	prefix, prefixLen, bits uint32
	base                    int
}{
	{0b10001, 5, 5, 0},
	{0b10010, 5, 7, 32},
	{0b10011, 5, 9, 160},
	{0b10100, 5, 10, 672},
	{0b10101, 5, 12, 1696},
	{0b101100, 6, 14, 5792},
	{0b101101, 6, 15, 22176},
	{0b1011100, 7, 18, 54944},
	{0b1011101, 7, 20, 317088},
	{0b10111100, 8, 20, 1365664},
	{0b10111101, 8, 21, 2414240},
}

func (w *bitWriter) zgfxMatch(distance, length int) {
	for i := len(zgfxDistances) - 1; i >= 0; i-- {
		d := zgfxDistances[i]
		if distance >= d.base {
			w.bits(uint(d.prefixLen), d.prefix)
			w.bits(uint(d.bits), uint32(distance-d.base))
			break
		}
	}
	if length == 3 {
		w.bits(1, 0)
		return
	}
	// Lengths 2^k...2^(k+1)-1 (k >= 2): k-1 ones, a zero, then k bits.
	k := 2
	for 1<<(k+1) <= length {
		k++
	}
	w.repeat(uint(k-1), 1)
	w.bits(1, 0)
	w.bits(uint(k), uint32(length-1<<k))
}

// compressSegment compresses data (at most zgfxMaxSegment bytes) into
// an RDP8_BULK_ENCODED_DATA structure, appending it to dst, and adds
// data to the history.
func (z *zgfxCompressor) compressSegment(dst, data []byte) []byte {
	// Make room in the history buffer, dropping the oldest bytes.
	if len(z.hist)+len(data) > 2*zgfxHistory {
		drop := len(z.hist) + len(data) - zgfxHistory
		z.hist = append(z.hist[:0], z.hist[drop:]...)
		z.base += int64(drop)
	}
	start := len(z.hist)
	z.hist = append(z.hist, data...)
	h := z.hist
	end := len(h)

	w := &bitWriter{b: make([]byte, 0, len(data)/2+16)}
	i := start
	for i < end {
		if end-i >= 4 {
			hv := zgfxHash(h[i:])
			cand := z.table[hv] - 1 - z.base // index into h, if valid
			z.table[hv] = z.base + int64(i) + 1
			if cand >= 0 && int(cand) < i && i-int(cand) <= zgfxHistory {
				c := int(cand)
				n := 0
				for i+n < end && n < zgfxMaxSegment && h[c+n] == h[i+n] {
					n++
				}
				if n >= zgfxMinMatch {
					w.zgfxMatch(i-c, n)
					// Index a few positions inside the match.
					for j := i + 1; j < i+n && j+4 <= end; j += max(1, n/8) {
						z.table[zgfxHash(h[j:])] = z.base + int64(j) + 1
					}
					i += n
					continue
				}
			}
		}
		lc := zgfxLiteralCode[h[i]]
		w.bits(uint(lc[1]), lc[0])
		i++
	}
	unused := (8 - w.ncur%8) % 8
	bits := w.flush()
	if len(bits)+1 >= len(data) {
		// Incompressible: send the bytes raw (they're still history).
		dst = append(dst, zgfxTypeRDP8)
		return append(dst, data...)
	}
	dst = append(dst, zgfxTypeRDP8|zgfxCompressed)
	dst = append(dst, bits...)
	return append(dst, byte(unused))
}

// segment wraps data in RDP_SEGMENTED_DATA, compressing each segment.
func (z *zgfxCompressor) segment(data []byte) []byte {
	if len(data) <= zgfxMaxSegment {
		return z.compressSegment([]byte{0xE0}, data)
	}
	n := (len(data) + zgfxMaxSegment - 1) / zgfxMaxSegment
	b := make([]byte, 0, len(data)/2)
	b = append(b, 0xE1) // MULTIPART
	b = binary.LittleEndian.AppendUint16(b, uint16(n))
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
	for off := 0; off < len(data); off += zgfxMaxSegment {
		seg := data[off:min(off+zgfxMaxSegment, len(data))]
		sizeAt := len(b)
		b = append(b, 0, 0, 0, 0)
		b = z.compressSegment(b, seg)
		binary.LittleEndian.PutUint32(b[sizeAt:], uint32(len(b)-sizeAt-4))
	}
	return b
}
