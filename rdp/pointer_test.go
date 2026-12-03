// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"bytes"
	"testing"
)

func TestFragment(t *testing.T) {
	data := make([]byte, 40000)
	for i := range data {
		data[i] = byte(i)
	}
	frags := fastPathUpdate{code: fpUpdatePointer, data: data}.fragment()
	if len(frags) != 3 {
		t.Fatalf("got %d fragments, want 3", len(frags))
	}
	wantFrag := []uint8{fpFragFirst, fpFragNext, fpFragLast}
	var joined []byte
	for i, f := range frags {
		if f.frag != wantFrag[i] {
			t.Errorf("fragment %d: frag = %d, want %d", i, f.frag, wantFrag[i])
		}
		if n := len(fastPathPDU(f)); n > maxFastPathUpdate {
			t.Errorf("fragment %d: PDU is %d bytes", i, n)
		}
		joined = append(joined, f.data...)
	}
	if !bytes.Equal(joined, data) {
		t.Error("fragments don't reassemble to the original")
	}
	if got := (fastPathUpdate{data: make([]byte, 100)}).fragment(); len(got) != 1 || got[0].frag != fpFragSingle {
		t.Errorf("small update fragmented: %+v", got)
	}
}

func codes(us []fastPathUpdate) []uint8 {
	var out []uint8
	for _, u := range us {
		out = append(out, u.code)
	}
	return out
}

func TestPointerTracker(t *testing.T) {
	arrow := &PointerShape{ID: 1, Width: 2, Height: 2, BGRA: make([]byte, 16)}
	ibeam := &PointerShape{ID: 2, Width: 2, Height: 2, And: []byte{1, 0, 0, 1}, Xor: []byte{0, 1, 1, 0}}
	pt := &pointerTracker{cache: pointerCache{size: 2}}

	steps := []struct {
		st   PointerState
		idle bool
		want []uint8
	}{
		{PointerState{Visible: true, X: 1, Y: 1, Shape: arrow}, true, []uint8{fpUpdatePointer}},
		{PointerState{Visible: true, X: 1, Y: 1, Shape: arrow}, true, nil},
		{PointerState{Visible: true, X: 5, Y: 5, Shape: arrow}, true, []uint8{fpUpdatePtrPosition}},
		{PointerState{Visible: true, X: 6, Y: 6, Shape: arrow}, false, nil}, // client is moving it
		{PointerState{Visible: true, X: 6, Y: 6, Shape: ibeam}, true, []uint8{fpUpdatePointer}},
		{PointerState{Visible: true, X: 6, Y: 6, Shape: arrow}, true, []uint8{fpUpdateCachedPtr}},
		{PointerState{Visible: false}, true, []uint8{fpUpdatePtrNull}},
		{PointerState{Visible: false}, true, nil},
		{PointerState{Visible: true, X: 6, Y: 6, Shape: arrow}, true, []uint8{fpUpdateCachedPtr}},
		{PointerState{Visible: true, X: 6, Y: 6}, true, []uint8{fpUpdatePtrDefault}},
	}
	for i, s := range steps {
		got := codes(pt.updates(s.st, s.idle))
		if !bytes.Equal(got, s.want) {
			t.Errorf("step %d: updates %v, want %v", i, got, s.want)
		}
	}
}

func TestNewPointerUpdateMono(t *testing.T) {
	// A 3x2 monochrome cursor: top row inverts, bottom row is white.
	s := &PointerShape{ID: 9, Width: 3, Height: 2, HotX: 1,
		And: []byte{1, 1, 1, 0, 0, 0},
		Xor: []byte{1, 1, 1, 1, 1, 1},
	}
	u := newPointerUpdate(s, 4)
	want := []byte{
		1, 0, // xorBpp
		4, 0, // cacheIndex
		1, 0, 0, 0, // hotspot
		3, 0, 2, 0, // width, height
		4, 0, // lengthAndMask
		4, 0, // lengthXorMask
		0xE0, 0, 0xE0, 0, // XOR rows, bottom-up, padded to 2 bytes
		0x00, 0, 0xE0, 0, // AND rows, bottom-up
	}
	if !bytes.Equal(u.data, want) {
		t.Errorf("got  % x\nwant % x", u.data, want)
	}
}

func TestGFXSendBatching(t *testing.T) {
	var pdus []byte
	for range 40 {
		pdus = append(pdus, gfxPDU(gfxWireToSurface1, make([]byte, 5000))...)
	}
	var msgs [][]byte
	splitGFX(pdus, func(b []byte) { msgs = append(msgs, b) })
	total := 0
	for _, m := range msgs {
		if len(m) > gfxMaxMessage {
			t.Errorf("message of %d bytes", len(m))
		}
		total += len(m)
	}
	if total != len(pdus) || len(msgs) < 3 {
		t.Errorf("got %d messages totaling %d bytes, want %d bytes", len(msgs), total, len(pdus))
	}
}
