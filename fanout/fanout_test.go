// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package fanout

import (
	"image"
	"testing"
	"time"

	"github.com/bradfitz/yardparty/rdp"
)

func fill(f *rdp.Frame, r image.Rectangle, v byte) {
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			f.Pix[y*f.Stride+x*4] = v
		}
	}
}

func TestViews(t *testing.T) {
	s := NewScreen()
	a := s.NewView()
	if a.Capture() != nil {
		t.Fatal("capture before any update")
	}
	s.Update(func(f *rdp.Frame) ([]image.Rectangle, bool) {
		*f = rdp.Frame{Width: 8, Height: 8, Stride: 32, Pix: make([]byte, 256)}
		fill(f, image.Rect(0, 0, 8, 8), 1)
		return nil, true
	})
	if f := a.Capture(); f.DirtyValid || f.Pix[0] != 1 {
		t.Fatalf("first capture: DirtyValid=%v pix=%d", f.DirtyValid, f.Pix[0])
	}
	r := image.Rect(2, 2, 4, 4)
	s.Update(func(f *rdp.Frame) ([]image.Rectangle, bool) {
		fill(f, r, 2)
		return []image.Rectangle{r}, false
	})
	// A view created after the change still gets everything.
	b := s.NewView()
	if f := b.Capture(); f.DirtyValid || f.Pix[2*32+2*4] != 2 {
		t.Fatalf("new view: DirtyValid=%v", f.DirtyValid)
	}
	f := a.Capture()
	if !f.DirtyValid || len(f.Dirty) != 1 || f.Dirty[0] != r || f.Pix[3*32+3*4] != 2 {
		t.Fatalf("view a: %+v", f.Dirty)
	}
	if f := a.Capture(); !f.DirtyValid || len(f.Dirty) != 0 {
		t.Fatalf("unchanged capture: %+v", f.Dirty)
	}
	if f := b.Capture(); !f.DirtyValid || len(f.Dirty) != 0 {
		t.Fatalf("view b unchanged capture: %+v", f.Dirty)
	}
	a.Close()
	b.Close()
	if len(s.views) != 0 {
		t.Fatal("views not removed")
	}
}

func TestWaitFirst(t *testing.T) {
	s := NewScreen()
	done := make(chan struct{})
	close(done)
	if s.WaitFirst(done) {
		t.Fatal("WaitFirst on empty screen with closed done = true")
	}
	go func() {
		time.Sleep(10 * time.Millisecond)
		s.Update(func(f *rdp.Frame) ([]image.Rectangle, bool) {
			*f = rdp.Frame{Width: 1, Height: 1, Stride: 4, Pix: make([]byte, 4)}
			return nil, true
		})
	}()
	if !s.WaitFirst(make(chan struct{})) {
		t.Fatal("WaitFirst = false")
	}
}
