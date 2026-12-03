// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

// Package evdev holds Linux input event codes (linux/input-event-codes.h)
// and their mapping from RDP input, shared by the Linux backends.
package evdev

import "github.com/bradfitz/yardparty/rdp"

// Mouse button codes.
const (
	BtnLeft   = 0x110
	BtnRight  = 0x111
	BtnMiddle = 0x112
	BtnSide   = 0x113
	BtnExtra  = 0x114
)

// Button returns the Linux button code for an RDP mouse button, or 0.
func Button(b rdp.MouseButton) uint16 {
	switch b {
	case rdp.ButtonLeft:
		return BtnLeft
	case rdp.ButtonRight:
		return BtnRight
	case rdp.ButtonMiddle:
		return BtnMiddle
	case rdp.ButtonX1:
		return BtnSide
	case rdp.ButtonX2:
		return BtnExtra
	}
	return 0
}

// KeyCode maps a PC/AT set 1 scancode (as sent by RDP clients) to a
// Linux input key code, or 0 if there is none. Linux key codes equal set 1 scancodes for the
// basic keys; E0-prefixed keys need a table.
func KeyCode(sc uint8, extended bool) uint16 {
	if !extended {
		if sc >= 1 && sc <= 0x58 {
			return uint16(sc)
		}
		return 0
	}
	return map[uint8]uint16{
		0x1C: 96,  // KEY_KPENTER
		0x1D: 97,  // KEY_RIGHTCTRL
		0x35: 98,  // KEY_KPSLASH
		0x37: 99,  // KEY_SYSRQ
		0x38: 100, // KEY_RIGHTALT
		0x47: 102, // KEY_HOME
		0x48: 103, // KEY_UP
		0x49: 104, // KEY_PAGEUP
		0x4B: 105, // KEY_LEFT
		0x4D: 106, // KEY_RIGHT
		0x4F: 107, // KEY_END
		0x50: 108, // KEY_DOWN
		0x51: 109, // KEY_PAGEDOWN
		0x52: 110, // KEY_INSERT
		0x53: 111, // KEY_DELETE
		0x5B: 125, // KEY_LEFTMETA
		0x5C: 126, // KEY_RIGHTMETA
		0x5D: 127, // KEY_COMPOSE
	}[sc]
}

// Keysym returns the X keysym for a Unicode code point, as used by
// keysym-based input APIs (Mutter, the xdg-desktop-portal).
func Keysym(cp rune) uint32 {
	if cp >= 0x20 && cp <= 0x7E || cp >= 0xA0 && cp <= 0xFF {
		return uint32(cp) // Latin-1 keysyms equal their code points
	}
	switch cp {
	case '\b':
		return 0xFF08 // BackSpace
	case '\t':
		return 0xFF09 // Tab
	case '\r', '\n':
		return 0xFF0D // Return
	case 0x1B:
		return 0xFF1B // Escape
	}
	return 0x01000000 | uint32(cp)
}
