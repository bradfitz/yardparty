// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package screencast

import (
	"fmt"
	"sync"
	"time"

	"github.com/bradfitz/yardparty/fanout"
	"github.com/bradfitz/yardparty/rdp"
)

// View is one connection's view of a Capture, implementing the Capture
// method of rdp.Desktop.
type View struct {
	c     *Capture
	view  *fanout.View
	mu    sync.Mutex // serializes Capture
	blank rdp.Frame
}

// NewView returns a new View of c.
func (c *Capture) NewView() *View {
	return &View{c: c, view: c.Screen.NewView()}
}

// Close releases the view.
func (v *View) Close() { v.view.Close() }

// Capture returns the latest screen contents and what changed since
// this View's previous Capture, waiting briefly for the first frame.
func (v *View) Capture() (*rdp.Frame, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f := v.view.Capture()
	if f == nil {
		timeout := make(chan struct{})
		t := time.AfterFunc(3*time.Second, func() { close(timeout) })
		v.c.Screen.WaitFirst(timeout)
		t.Stop()
		f = v.view.Capture()
	}
	if f == nil {
		if err := v.c.Err(); err != nil {
			return nil, fmt.Errorf("screencast: %w", err)
		}
		if v.blank.Pix == nil {
			v.blank = rdp.Frame{Width: 64, Height: 64, Stride: 256, Pix: make([]byte, 64*256)}
		}
		v.blank.DirtyValid, v.blank.Dirty = true, nil
		return &v.blank, nil
	}
	return f, nil
}
