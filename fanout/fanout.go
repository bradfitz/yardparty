// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

// Package fanout shares one captured screen among several RDP
// connections. Capture APIs that report damage relative to their
// previous capture (ScreenCaptureKit, Wayland screencopy) can't serve
// several consumers directly, so a Screen keeps the latest contents and,
// for each View, what changed since that View's last capture.
package fanout

import (
	"image"
	"sync"

	"github.com/bradfitz/yardparty/rdp"
)

// maxDirty is the number of accumulated dirty regions beyond which a
// View just copies the whole frame.
const maxDirty = 512

// Screen is the shared screen contents.
type Screen struct {
	mu    sync.Mutex
	cond  *sync.Cond // broadcast on Update
	frame rdp.Frame  // latest contents; Pix is nil until the first Update
	views map[*View]bool
}

// View is one consumer's copy of a Screen.
type View struct {
	s     *Screen
	frame rdp.Frame

	// Guarded by s.mu.
	dirty []image.Rectangle // changed since this view's last Capture
	all   bool              // whole frame changed
}

// NewScreen returns an empty Screen.
func NewScreen() *Screen {
	s := &Screen{views: map[*View]bool{}}
	s.cond = sync.NewCond(&s.mu)
	return s
}

// Update lets fn modify the shared frame in place. fn may replace the
// frame (for instance, to resize it) and reports the regions it changed,
// or all if it changed everything. A size change always counts as all.
func (s *Screen) Update(fn func(f *rdp.Frame) (dirty []image.Rectangle, all bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, h := s.frame.Width, s.frame.Height
	dirty, all := fn(&s.frame)
	if s.frame.Width != w || s.frame.Height != h {
		all = true
	}
	if !all && len(dirty) == 0 {
		return
	}
	for v := range s.views {
		if all || v.all || len(v.dirty)+len(dirty) > maxDirty {
			v.all, v.dirty = true, v.dirty[:0]
			continue
		}
		v.dirty = append(v.dirty, dirty...)
	}
	s.cond.Broadcast()
}

// NewView returns a View whose first Capture returns the whole frame.
func (s *Screen) NewView() *View {
	v := &View{s: s, all: true}
	s.mu.Lock()
	s.views[v] = true
	s.mu.Unlock()
	return v
}

// Close stops tracking changes for v.
func (v *View) Close() {
	v.s.mu.Lock()
	delete(v.s.views, v)
	v.s.mu.Unlock()
}

// Capture brings v's frame up to date and returns it, with Dirty listing
// what changed since v's previous Capture. It returns nil if the Screen
// has no contents yet. The returned frame is v's own and stays valid
// until v's next Capture; Captures of one View must not run concurrently.
func (v *View) Capture() *rdp.Frame {
	s := v.s
	s.mu.Lock()
	defer s.mu.Unlock()
	src := &s.frame
	if src.Pix == nil {
		return nil
	}
	f := &v.frame
	if f.Width != src.Width || f.Height != src.Height || f.Stride != src.Stride {
		*f = rdp.Frame{Width: src.Width, Height: src.Height, Stride: src.Stride, Pix: make([]byte, len(src.Pix))}
		v.all = true
	}
	if v.all {
		copy(f.Pix, src.Pix)
		f.DirtyValid, f.Dirty = false, nil
	} else {
		bounds := image.Rect(0, 0, f.Width, f.Height)
		for _, r := range v.dirty {
			r = r.Intersect(bounds)
			for y := r.Min.Y; y < r.Max.Y; y++ {
				o := y*f.Stride + r.Min.X*4
				copy(f.Pix[o:o+r.Dx()*4], src.Pix[o:])
			}
		}
		f.DirtyValid = true
		f.Dirty = append(f.Dirty[:0], v.dirty...)
	}
	f.Moves = nil
	v.all, v.dirty = false, v.dirty[:0]
	return f
}

// WaitFirst blocks until the Screen has contents or until done is
// closed, and reports whether it has contents.
func (s *Screen) WaitFirst(done <-chan struct{}) bool {
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-done:
			s.mu.Lock()
			s.cond.Broadcast()
			s.mu.Unlock()
		case <-stop:
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.frame.Pix == nil {
		select {
		case <-done:
			return false
		default:
		}
		s.cond.Wait()
	}
	return true
}
