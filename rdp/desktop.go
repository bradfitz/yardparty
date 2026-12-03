// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package rdp

import (
	"image"
	"net"
)

// Frame is a captured screen image in 32-bit BGRX format, top-down.
type Frame struct {
	Width, Height int
	Stride        int // bytes per row
	Pix           []byte

	// DirtyValid reports whether Dirty lists every region that may have
	// changed since the previous frame returned by the same Desktop. If
	// false, any part of the frame may have changed.
	DirtyValid bool
	Dirty      []image.Rectangle

	// Moves, valid only if DirtyValid, lists regions that were copied
	// within the screen since the previous frame (scrolling, window
	// drags), in the order they happened, before the content changes in
	// Dirty. Move destinations are also included in Dirty, so consumers
	// may ignore Moves.
	Moves []Move
}

// Move describes a copy of the rectangle of size Dst.Size() at Src to
// Dst.
type Move struct {
	Src image.Point
	Dst image.Rectangle
}

// ApplyMove copies m within f, as a client applying a screen-to-screen
// copy would, handling overlap.
func (f *Frame) ApplyMove(m Move) {
	b := f.Bounds()
	dst := m.Dst.Intersect(b)
	src := dst.Add(m.Src.Sub(m.Dst.Min))
	if dst.Empty() || !src.In(b) {
		return
	}
	n := dst.Dx() * 4
	row := func(y int) {
		sy := y - dst.Min.Y + src.Min.Y
		copy(f.Pix[y*f.Stride+dst.Min.X*4:y*f.Stride+dst.Min.X*4+n], f.Pix[sy*f.Stride+src.Min.X*4:])
	}
	if dst.Min.Y > src.Min.Y {
		for y := dst.Max.Y - 1; y >= dst.Min.Y; y-- {
			row(y)
		}
	} else {
		for y := dst.Min.Y; y < dst.Max.Y; y++ {
			row(y)
		}
	}
}

// Bounds returns the frame's rectangle.
func (f *Frame) Bounds() image.Rectangle { return image.Rect(0, 0, f.Width, f.Height) }

// MouseButton identifies a mouse button.
type MouseButton uint8

const (
	ButtonNone MouseButton = iota
	ButtonLeft
	ButtonRight
	ButtonMiddle
	ButtonX1
	ButtonX2
)

// MouseEvent is a pointer event from the client.
type MouseEvent struct {
	X, Y   int         // absolute position in desktop coordinates
	NoMove bool        // X and Y are not meaningful (wheel events)
	Button MouseButton // ButtonNone for pure moves and wheel events
	Down   bool        // button pressed (vs released); only if Button != ButtonNone
	Wheel  int         // vertical wheel rotation, positive away from the user (120 = one notch)
	HWheel int         // horizontal wheel rotation
}

// KeyEvent is a keyboard event from the client.
type KeyEvent struct {
	Down bool

	// Scancode is the PC/AT set 1 scancode, valid if !IsUnicode.
	Scancode  uint8
	Extended  bool // E0 prefix
	Extended1 bool // E1 prefix (Pause)

	// Unicode is a UTF-16 code unit, valid if IsUnicode.
	Unicode   uint16
	IsUnicode bool
}

// Lock key toggle flags for Desktop.SyncToggles.
const (
	ToggleScrollLock = 0x1
	ToggleNumLock    = 0x2
	ToggleCapsLock   = 0x4
	ToggleKanaLock   = 0x8
)

// Desktop is a screen that a client views and controls.
type Desktop interface {
	// Capture returns the current screen contents. The returned frame
	// may be reused by the next call to Capture.
	Capture() (*Frame, error)

	// Key injects a keyboard event.
	Key(KeyEvent)

	// Mouse injects a mouse event.
	Mouse(MouseEvent)

	// SyncToggles reports the client's lock key states, sent when the
	// client gains focus.
	SyncToggles(flags uint32)

	// Close releases resources when the client disconnects.
	Close() error
}

// ConnInfo describes a client connection that is requesting a session.
type ConnInfo struct {
	RemoteAddr net.Addr
	ClientName string
	Domain     string
	User       string
	Password   string
	Width      int // client's requested desktop size
	Height     int

	// NLA is the completed security context if the client authenticated
	// with Network Level Authentication, else nil. The credentials
	// above then came from CredSSP and were already verified by NLA.
	NLA SecurityContext
}

// inputSink is the internal adapter from parsed input to a Desktop.
type inputSink interface {
	key(KeyEvent)
	mouse(MouseEvent)
	sync(uint32)
}
