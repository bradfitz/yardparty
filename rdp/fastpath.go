// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
)

// maxFastPathUpdate is the largest fast-path output PDU the server builds.
// The length field could express up to 0x7FFF bytes, but Microsoft
// clients (mstsc and the macOS Windows App) disconnect with protocol
// error 0x1204 on PDUs larger than 0x3FFF.
const maxFastPathUpdate = 0x3FFF

// Fast-path output update codes ([MS-RDPBCGR] 2.2.9.1.2.1).
const (
	fpUpdateOrders      = 0x0
	fpUpdateBitmap      = 0x1
	fpUpdateSynchronize = 0x3
	fpUpdateSurfCmds    = 0x4
	fpUpdatePtrNull     = 0x5
	fpUpdatePtrDefault  = 0x6
	fpUpdatePtrPosition = 0x8
	fpUpdateColorPtr    = 0x9
	fpUpdateCachedPtr   = 0xA
	fpUpdatePointer     = 0xB
	fpUpdateLargePtr    = 0xC
)

// Fast-path update fragmentation values.
const (
	fpFragSingle = 0
	fpFragLast   = 1
	fpFragFirst  = 2
	fpFragNext   = 3
)

// fastPathUpdate is one update within a fast-path output PDU.
type fastPathUpdate struct {
	code uint8
	frag uint8
	data []byte
}

// fragment splits u into fragments that each fit in their own fast-path
// PDU. If u already fits, it returns u unchanged.
func (u fastPathUpdate) fragment() []fastPathUpdate {
	const max = maxFastPathUpdate - 6 // PDU header and update header
	if len(u.data) <= max {
		return []fastPathUpdate{u}
	}
	var out []fastPathUpdate
	for off := 0; off < len(u.data); off += max {
		f := fastPathUpdate{code: u.code, frag: fpFragNext, data: u.data[off:min(off+max, len(u.data))]}
		switch {
		case off == 0:
			f.frag = fpFragFirst
		case off+max >= len(u.data):
			f.frag = fpFragLast
		}
		out = append(out, f)
	}
	return out
}

// fastPathPDU builds a fast-path output PDU containing updates. The caller
// must keep the total size within maxFastPathUpdate.
func fastPathPDU(updates ...fastPathUpdate) []byte {
	n := 3
	for _, u := range updates {
		n += 3 + len(u.data)
	}
	b := make([]byte, 0, n)
	b = append(b, 0x00, byte(0x80|n>>8), byte(n))
	for _, u := range updates {
		b = append(b, u.code&0x0F|u.frag<<4)
		b = binary.LittleEndian.AppendUint16(b, uint16(len(u.data)))
		b = append(b, u.data...)
	}
	return b
}

// readPDU reads either a TPKT (slow-path) PDU or a fast-path input PDU.
// For slow-path PDUs it returns the TPKT payload and fastPath=false. For
// fast-path PDUs it returns the bytes after the length field (the event
// count header byte is returned separately as hdr).
func readPDU(br *bufio.Reader) (payload []byte, fastPath bool, hdr byte, err error) {
	b0, err := br.ReadByte()
	if err != nil {
		return nil, false, 0, err
	}
	if b0 == 0x03 {
		if err := br.UnreadByte(); err != nil {
			return nil, false, 0, err
		}
		p, err := readTPKT(br)
		return p, false, 0, err
	}
	if b0&0x3 != 0 {
		return nil, false, 0, fmt.Errorf("rdp: unknown PDU action %#x", b0)
	}
	l1, err := br.ReadByte()
	if err != nil {
		return nil, false, 0, err
	}
	n := int(l1)
	hlen := 2
	if l1&0x80 != 0 {
		l2, err := br.ReadByte()
		if err != nil {
			return nil, false, 0, err
		}
		n = int(l1&0x7F)<<8 | int(l2)
		hlen = 3
	}
	if n < hlen {
		return nil, false, 0, fmt.Errorf("rdp: bad fast-path length %d", n)
	}
	buf := make([]byte, n-hlen)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, false, 0, err
	}
	return buf, true, b0, nil
}

// Fast-path input event codes ([MS-RDPBCGR] 2.2.8.1.2.2).
const (
	fpInputScancode = 0
	fpInputMouse    = 1
	fpInputMouseX   = 2
	fpInputSync     = 3
	fpInputUnicode  = 4
	fpInputRelMouse = 5
	fpInputQoE      = 6
)

// parseFastPathInput decodes the events of a fast-path input PDU and calls
// the corresponding methods on h.
func parseFastPathInput(hdr byte, p []byte, h inputSink) error {
	if hdr>>6 != 0 {
		return fmt.Errorf("rdp: encrypted fast-path input not supported")
	}
	r := &reader{b: p}
	n := int(hdr>>2) & 0xF
	if n == 0 {
		n = int(r.u8())
	}
	for range n {
		eh := r.u8()
		flags := eh & 0x1F
		switch eh >> 5 {
		case fpInputScancode:
			code := r.u8()
			if r.err != nil {
				break
			}
			h.key(KeyEvent{
				Scancode:  code,
				Down:      flags&0x01 == 0,
				Extended:  flags&0x02 != 0,
				Extended1: flags&0x04 != 0,
			})
		case fpInputUnicode:
			code := r.u16()
			if r.err != nil {
				break
			}
			h.key(KeyEvent{Unicode: code, IsUnicode: true, Down: flags&0x01 == 0})
		case fpInputMouse:
			pf, x, y := r.u16(), r.u16(), r.u16()
			if r.err != nil {
				break
			}
			h.mouse(decodeMouse(pf, x, y, false))
		case fpInputMouseX:
			pf, x, y := r.u16(), r.u16(), r.u16()
			if r.err != nil {
				break
			}
			h.mouse(decodeMouse(pf, x, y, true))
		case fpInputSync:
			h.sync(uint32(flags))
		case fpInputRelMouse:
			r.skip(6)
		case fpInputQoE:
			r.skip(4)
		default:
			return fmt.Errorf("rdp: unknown fast-path input event %d", eh>>5)
		}
	}
	return r.err
}

// Pointer flags ([MS-RDPBCGR] 2.2.8.1.1.3.1.1.3).
const (
	ptrFlagsHWheel        = 0x0400
	ptrFlagsWheel         = 0x0200
	ptrFlagsWheelNegative = 0x0100
	ptrFlagsMove          = 0x0800
	ptrFlagsDown          = 0x8000
	ptrFlagsButton1       = 0x1000
	ptrFlagsButton2       = 0x2000
	ptrFlagsButton3       = 0x4000

	ptrXFlagsDown    = 0x8000
	ptrXFlagsButton1 = 0x0001
	ptrXFlagsButton2 = 0x0002
)

func decodeMouse(pf, x, y uint16, extended bool) MouseEvent {
	ev := MouseEvent{X: int(x), Y: int(y)}
	if extended {
		ev.Down = pf&ptrXFlagsDown != 0
		switch {
		case pf&ptrXFlagsButton1 != 0:
			ev.Button = ButtonX1
		case pf&ptrXFlagsButton2 != 0:
			ev.Button = ButtonX2
		}
		return ev
	}
	if pf&(ptrFlagsWheel|ptrFlagsHWheel) != 0 {
		v := int(pf & 0x1FF)
		if pf&ptrFlagsWheelNegative != 0 {
			v -= 0x200
		}
		if pf&ptrFlagsWheel != 0 {
			ev.Wheel = v
		} else {
			ev.HWheel = v
		}
		ev.NoMove = true
		return ev
	}
	ev.Down = pf&ptrFlagsDown != 0
	switch {
	case pf&ptrFlagsButton1 != 0:
		ev.Button = ButtonLeft
	case pf&ptrFlagsButton2 != 0:
		ev.Button = ButtonRight
	case pf&ptrFlagsButton3 != 0:
		ev.Button = ButtonMiddle
	}
	return ev
}

// parseSlowPathInput decodes a slow-path Input Event PDU.
func parseSlowPathInput(p []byte, h inputSink) error {
	r := &reader{b: p}
	n := int(r.u16())
	r.u16() // pad
	for range n {
		r.u32() // eventTime
		typ := r.u16()
		a, b, c := r.u16(), r.u16(), r.u16()
		if r.err != nil {
			return r.err
		}
		switch typ {
		case 0x0000: // INPUT_EVENT_SYNC; a is padding, b|c<<16 the toggle flags
			h.sync(uint32(b) | uint32(c)<<16)
		case 0x0004: // INPUT_EVENT_SCANCODE
			h.key(KeyEvent{
				Scancode:  uint8(b),
				Down:      a&0x8000 == 0,
				Extended:  a&0x0100 != 0,
				Extended1: a&0x0200 != 0,
			})
		case 0x0005: // INPUT_EVENT_UNICODE
			h.key(KeyEvent{Unicode: b, IsUnicode: true, Down: a&0x8000 == 0})
		case 0x8001: // INPUT_EVENT_MOUSE
			h.mouse(decodeMouse(a, b, c, false))
		case 0x8002: // INPUT_EVENT_MOUSEX
			h.mouse(decodeMouse(a, b, c, true))
		}
	}
	return nil
}
