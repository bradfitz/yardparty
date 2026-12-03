// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package gnomedesk

import (
	"image"

	"github.com/bradfitz/yardparty/pipewire"
	"github.com/bradfitz/yardparty/rdp"
)

// capture receives the screencast's frames over PipeWire.
type capture struct {
	st *pipewire.Stream
}

func startCapture(s *session, node uint32) (*capture, error) {
	st, err := pipewire.ConnectVideo(node, s.onFrame)
	if err != nil {
		return nil, err
	}
	return &capture{st: st}, nil
}

func (c *capture) close() { c.st.Close() }

// onFrame applies a frame to the shared screen and cursor state. It runs
// on the PipeWire data goroutine and must finish with f before
// returning.
func (s *session) onFrame(f *pipewire.Frame) {
	if c := f.Cursor; c != nil {
		s.mu.Lock()
		s.pointer.Visible = c.Visible
		s.pointer.X, s.pointer.Y = c.X, c.Y
		if c.Bitmap != nil {
			s.shapeSeq++
			s.pointer.Shape = &rdp.PointerShape{
				ID:    s.shapeSeq,
				Width: c.Width, Height: c.Height,
				HotX: c.HotX, HotY: c.HotY,
				BGRA: c.Bitmap,
			}
		}
		s.mu.Unlock()
	}
	if f.Data == nil || f.Width <= 0 || f.Height <= 0 {
		return
	}
	swap := f.Format == pipewire.FormatRGBx || f.Format == pipewire.FormatRGBA
	s.screen.Update(func(fr *rdp.Frame) ([]image.Rectangle, bool) {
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

// Pointer implements rdp.PointerSource.
func (d *Desktop) Pointer() (rdp.PointerState, error) {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	return d.s.pointer, nil
}
