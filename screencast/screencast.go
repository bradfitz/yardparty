// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

// Package screencast turns a PipeWire screencast stream (as offered by
// Mutter, the xdg-desktop-portal or KWin) into a shared screen and
// cursor state for RDP desktops.
package screencast

import (
	"image"
	"sync"

	"github.com/bradfitz/yardparty/fanout"
	"github.com/bradfitz/yardparty/pipewire"
	"github.com/bradfitz/yardparty/rdp"
)

// Capture receives a screencast's frames.
type Capture struct {
	Screen *fanout.Screen

	st *pipewire.Stream

	mu       sync.Mutex
	pointer  rdp.PointerState
	shapeSeq uint64
	width    int // latest frame size
	height   int
}

// New returns a Capture with an empty screen; connect it to a stream
// with Start or StartFD.
func New() *Capture {
	return &Capture{Screen: fanout.NewScreen()}
}

// Start consumes node from the user's PipeWire daemon.
func (c *Capture) Start(node uint32) error {
	st, err := pipewire.ConnectVideo(node, c.onFrame)
	if err != nil {
		return err
	}
	c.st = st
	return nil
}

// StartFD consumes node over an existing PipeWire connection, such as
// one from the portal's OpenPipeWireRemote. It takes ownership of fd.
func (c *Capture) StartFD(fd int, node uint32) error {
	st, err := pipewire.ConnectVideoFD(fd, node, c.onFrame)
	if err != nil {
		return err
	}
	c.st = st
	return nil
}

// Close stops the stream.
func (c *Capture) Close() {
	if c.st != nil {
		c.st.Close()
	}
}

// Err returns the error that stopped the stream, if any.
func (c *Capture) Err() error {
	if c.st == nil {
		return nil
	}
	return c.st.Err()
}

// Size returns the size of the latest frame, or zeros before the first.
func (c *Capture) Size() (w, h int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.width, c.height
}

// Pointer returns the cursor state from the stream's metadata.
func (c *Capture) Pointer() rdp.PointerState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pointer
}

// onFrame applies a frame to the shared screen and cursor state. It runs
// on the PipeWire data goroutine and must finish with f before
// returning.
func (c *Capture) onFrame(f *pipewire.Frame) {
	if cur := f.Cursor; cur != nil {
		c.mu.Lock()
		c.pointer.Visible = cur.Visible
		c.pointer.X, c.pointer.Y = cur.X, cur.Y
		if cur.Bitmap != nil {
			c.shapeSeq++
			c.pointer.Shape = &rdp.PointerShape{
				ID:    c.shapeSeq,
				Width: cur.Width, Height: cur.Height,
				HotX: cur.HotX, HotY: cur.HotY,
				BGRA: cur.Bitmap,
			}
		}
		c.mu.Unlock()
	}
	if f.Data == nil || f.Width <= 0 || f.Height <= 0 {
		return
	}
	c.mu.Lock()
	c.width, c.height = f.Width, f.Height
	c.mu.Unlock()
	swap := f.Format == pipewire.FormatRGBx || f.Format == pipewire.FormatRGBA
	c.Screen.Update(func(fr *rdp.Frame) ([]image.Rectangle, bool) {
		all := f.Damage == nil
		if fr.Width != f.Width || fr.Height != f.Height {
			*fr = rdp.Frame{Width: f.Width, Height: f.Height, Stride: f.Width * 4, Pix: make([]byte, f.Width*f.Height*4)}
			all = true
		}
		bounds := image.Rect(0, 0, f.Width, f.Height)
		rects := f.Damage
		if all {
			rects = []image.Rectangle{bounds}
		}
		for _, r := range rects {
			r = r.Intersect(bounds)
			for y := r.Min.Y; y < r.Max.Y; y++ {
				src := f.Data[y*f.Stride+r.Min.X*4 : y*f.Stride+r.Max.X*4]
				dst := fr.Pix[y*fr.Stride+r.Min.X*4 : y*fr.Stride+r.Max.X*4]
				copy(dst, src)
				if swap {
					for i := 0; i < len(dst); i += 4 {
						dst[i], dst[i+2] = dst[i+2], dst[i]
					}
				}
			}
		}
		if all {
			return nil, true
		}
		return f.Damage, false
	})
}
